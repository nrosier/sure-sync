package syncer

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"sure-sync/internal/domain"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
)

// sourceActual is the source name stored on Actual-derived sync_entities rows.
const sourceActual = "actual"

// Entity types for categories and tags in sync_entities (SPEC §5).
const (
	entityCategory = "category"
	entityTag      = "tag"
)

// syncCategories reconciles Actual category groups, then child categories,
// against Sure (SPEC §4.2, §5). Only a broken Sure list is fatal; item errors
// are counted with itemError.
func syncCategories(ctx context.Context, rs *runState) error {
	for _, c := range rs.sureCategories {
		if c.ID == "" {
			return errors.New("sure category list has an entry without an id")
		}
	}
	var groups, children []domain.Category
	seen := make(map[string]bool, len(rs.categories))
	for _, c := range rs.categories {
		seen[c.SourceID] = true
		if c.ParentSourceID == "" {
			groups = append(groups, c)
		} else {
			children = append(children, c)
		}
	}
	claimed := make(map[string]bool, len(rs.sureCategories))
	for _, c := range append(groups, children...) {
		if err := syncOneCategory(ctx, rs, c, claimed); err != nil {
			logItemError(entityCategory, err)
			rs.itemError()
		}
	}
	markRemoved(rs, entityCategory, seen)
	return nil
}

// syncOneCategory applies cases A to C to one category. Case A adopts a
// matching Sure category or creates one. Case B is a no-op. Case C logs drift
// and writes nothing.
func syncOneCategory(ctx context.Context, rs *runState, c domain.Category, claimed map[string]bool) error {
	var parentID *string
	if c.ParentSourceID != "" {
		pid, ok := rs.resolver.Categories[c.ParentSourceID]
		if !ok {
			return errors.New("parent category is not synced")
		}
		parentID = &pid
	}
	req := sure.CategoryRequest{Name: c.Name, ParentID: parentID}
	hash, err := sure.Hash(req)
	if err != nil {
		return err
	}

	stored, found, err := rs.deps.Store.GetEntity(sourceActual, entityCategory, c.SourceID)
	if err != nil {
		return err
	}
	if found && !stored.IsDeleted {
		rs.resolver.Categories[c.SourceID] = stored.SureID
		if stored.PayloadHash != hash {
			logDrift(entityCategory)
		}
		return nil
	}

	sureID, adopted := findSureCategory(rs.sureCategories, req, claimed)
	switch {
	case adopted:
		claimed[sureID] = true
	case !rs.writeOK():
		rs.sum.Created++
		rs.resolver.Categories[c.SourceID] = dryRunID(c.SourceID)
		return nil
	default:
		created, err := rs.deps.Sure.CreateCategory(ctx, req)
		if err != nil {
			return err
		}
		if created == nil || created.ID == "" {
			return errors.New("sure returned a category without an id")
		}
		sureID = created.ID
		rs.sum.Created++
	}
	rs.resolver.Categories[c.SourceID] = sureID
	if !rs.writeOK() {
		return nil
	}
	return rs.deps.Store.UpsertEntity(state.Entity{
		Source:       sourceActual,
		EntityType:   entityCategory,
		SourceID:     c.SourceID,
		SureID:       sureID,
		PayloadHash:  hash,
		LastSyncedAt: time.Now().UTC(),
	})
}

// findSureCategory returns the first unclaimed Sure category with the same
// name (case-insensitive) and the same parent as req. A nil ParentID matches
// top-level categories only.
func findSureCategory(list []sure.Category, req sure.CategoryRequest, claimed map[string]bool) (string, bool) {
	wantParent := ""
	if req.ParentID != nil {
		wantParent = *req.ParentID
	}
	for _, sc := range list {
		if claimed[sc.ID] || !strings.EqualFold(sc.Name, req.Name) {
			continue
		}
		if sureParentID(sc) != wantParent {
			continue
		}
		return sc.ID, true
	}
	return "", false
}

// sureParentID returns the parent id of a Sure category, or "" when top-level.
func sureParentID(c sure.Category) string {
	if c.Parent == nil {
		return ""
	}
	return c.Parent.ID
}

// syncTags resolves the tags used by mapped transactions against Sure. Tags
// are keyed by their lowercased name, so case variants resolve to one tag.
func syncTags(ctx context.Context, rs *runState) error {
	for _, t := range rs.sureTags {
		if t.ID == "" {
			return errors.New("sure tag list has an entry without an id")
		}
	}
	seen := make(map[string]bool)
	for _, name := range tagNamesInUse(rs) {
		seen[strings.ToLower(name)] = true
		if err := syncOneTag(ctx, rs, name); err != nil {
			logItemError(entityTag, err)
			rs.itemError()
		}
	}
	markRemoved(rs, entityTag, seen)
	return nil
}

// tagNamesInUse returns the distinct tag names of mapped transactions dated on
// or after the history start date. The first spelling seen wins. Rows of
// skipped accounts, and older rows (exported only for the starting balance),
// are ignored.
func tagNamesInUse(rs *runState) []string {
	var out []string
	seen := make(map[string]bool)
	for _, tx := range rs.transactions {
		if rs.accountSkipped(tx.AccountSourceID) || tx.Date < rs.historyStart() {
			continue
		}
		for _, name := range tx.TagNames {
			key := strings.ToLower(name)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, name)
		}
	}
	return out
}

// syncOneTag applies cases A to C to one tag. A tag already in Sure is adopted;
// a missing one is created. A stored tag whose name is in Sure is only checked
// for drift.
func syncOneTag(ctx context.Context, rs *runState, name string) error {
	key := strings.ToLower(name)
	req := sure.TagRequest{Name: name}
	hash, err := sure.Hash(req)
	if err != nil {
		return err
	}
	stored, found, err := rs.deps.Store.GetEntity(sourceActual, entityTag, key)
	if err != nil {
		return err
	}
	sureID, inSure := rs.resolver.Tags[key]
	if found && !stored.IsDeleted && stored.PayloadHash != hash {
		logDrift(entityTag)
	}
	if inSure && found && !stored.IsDeleted {
		return nil
	}

	if !inSure {
		if !rs.writeOK() {
			rs.sum.Created++
			rs.resolver.Tags[key] = dryRunID(key)
			return nil
		}
		created, err := rs.deps.Sure.CreateTag(ctx, req)
		if err != nil {
			return err
		}
		if created == nil || created.ID == "" {
			return errors.New("sure returned a tag without an id")
		}
		sureID = created.ID
		rs.resolver.Tags[key] = sureID
		rs.sum.Created++
	}
	if !rs.writeOK() {
		return nil
	}
	return rs.deps.Store.UpsertEntity(state.Entity{
		Source:       sourceActual,
		EntityType:   entityTag,
		SourceID:     key,
		SureID:       sureID,
		PayloadHash:  hash,
		LastSyncedAt: time.Now().UTC(),
	})
}

// markRemoved handles case D for categories and tags: a stored row whose
// source id is no longer present is marked deleted locally. Nothing is sent to
// Sure. Store errors are counted as item errors.
func markRemoved(rs *runState, entityType string, present map[string]bool) {
	stored, err := rs.deps.Store.ListEntities(sourceActual, entityType, false)
	if err != nil {
		logItemError(entityType, err)
		rs.itemError()
		return
	}
	for _, e := range stored {
		if present[e.SourceID] {
			continue
		}
		logRemoved(entityType)
		if !rs.writeOK() {
			continue
		}
		if err := rs.deps.Store.MarkDeleted(sourceActual, entityType, e.SourceID, time.Now().UTC()); err != nil {
			logItemError(entityType, err)
			rs.itemError()
		}
	}
}

// dryRunID is a placeholder Sure id used in dry-run so later mapping can
// proceed. It is never stored or sent.
func dryRunID(sourceID string) string {
	return "dry-run:" + sourceID
}

// logDrift records a source change that sure-sync does not write to Sure (E4).
// It logs the entity kind only, never a name or id.
func logDrift(entity string) {
	slog.Warn("sync drift: source change not written to Sure", "entity", entity)
}

// logRemoved records a source removal that is marked locally only (E4).
func logRemoved(entity string) {
	slog.Info("removed from source: marked deleted locally, Sure unchanged", "entity", entity)
}

// logItemError records one failed item with the entity kind and the reason.
// For a Sure API error it logs the method, path, HTTP status, and the response
// body as the client already holds it (JSON only, at most 300 characters, API
// key redacted). Any other error is logged by its text: client and decode
// errors name a field, never a value, and never carry the API key.
func logItemError(entity string, err error) {
	attrs := []any{"entity", entity}
	var apiErr *sure.APIError
	switch {
	case err == nil:
	case errors.As(err, &apiErr):
		attrs = append(attrs, "method", apiErr.Method, "path", apiErr.Path, "status", apiErr.Status)
		if apiErr.Message != "" {
			attrs = append(attrs, "body", apiErr.Message)
		}
	default:
		attrs = append(attrs, "error", err.Error())
	}
	slog.Error("sync item failed", attrs...)
}
