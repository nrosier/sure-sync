// Read-only probe for Actual Budget. Prints only counts, field names and
// shape flags as JSON. Never prints names, payees, notes, IDs, balances or amounts.
// Calls only: init, downloadBudget, getAccounts, getCategoryGroups,
// getCategories, getPayees, getTransactions, shutdown.

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import * as api from '@actual-app/api';

const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(scriptDir, '..', '..');
const envPath = path.join(repoRoot, '.env.local');

try {
  process.loadEnvFile(envPath);
} catch (err) {
  if (err?.code !== 'ENOENT') {
    console.log(JSON.stringify({ status: 'error', stage: 'init', errorName: err?.name ?? 'Error', message: 'failed to load .env.local' }));
    process.exit(1);
  }
  // No .env.local: fall through; required vars below may still come from the process env.
}

const serverURL = process.env.ACTUAL_SERVER_URL ?? '';
const password = process.env.ACTUAL_PASSWORD ?? '';
const syncId = process.env.ACTUAL_SYNC_ID ?? '';
const encryption = process.env.ACTUAL_ENCRYPTION_PASSWORD ?? '';

const missing = [
  ['ACTUAL_SERVER_URL', serverURL],
  ['ACTUAL_PASSWORD', password],
  ['ACTUAL_SYNC_ID', syncId],
].filter(([, value]) => !value);

if (missing.length > 0) {
  for (const [name] of missing) {
    console.log(`missing: ${name}`);
  }
  process.exit(2);
}

const secrets = [password, encryption, serverURL, syncId].filter((value) => value);

let serverHost = null;
try {
  serverHost = new URL(serverURL).host || null;
} catch {
  // Unparseable server URL: no host guard available; the value redaction still applies.
}

function redact(text) {
  let out = String(text);
  for (const secret of secrets) {
    out = out.split(secret).join('[redacted]');
  }
  return out;
}

function fail(stage, err) {
  let message = redact(err?.message ?? err);
  // Second guard: withhold the message if the server host survived redaction.
  if (serverHost && message.includes(serverHost)) {
    message = '[withheld: may contain server address]';
  }
  const payload = {
    status: 'error',
    stage,
    errorName: err?.name ?? 'Error',
    message,
  };
  console.log(JSON.stringify(payload));
  process.exit(1);
}

function localISODate(date) {
  const pad = (n) => String(n).padStart(2, '0');
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
}

function fieldNamesOf(rows) {
  const names = new Set();
  for (const row of rows) {
    if (row && typeof row === 'object') {
      for (const key of Object.keys(row)) names.add(key);
    }
  }
  return [...names].sort();
}

const dataDirRaw = process.env.ACTUAL_DATA_DIR || path.join('data', 'actual-cache');
const dataDir = path.resolve(repoRoot, dataDirRaw);

let stage = 'init';
let failure = null;
try {
  fs.mkdirSync(dataDir, { recursive: true });
  await api.init({ dataDir, serverURL, password });

  stage = 'download';
  await api.downloadBudget(syncId, encryption ? { password: encryption } : undefined);

  stage = 'read';
  const accounts = await api.getAccounts();
  const categoryGroups = await api.getCategoryGroups();
  const categories = await api.getCategories();
  const payees = await api.getPayees();

  const transactions = [];
  for (const account of accounts) {
    const rows = await api.getTransactions(account.id, '1900-01-01', localISODate(new Date()));
    for (const row of rows) transactions.push(row);
  }

  let amountIsInteger = true;
  let hasParentRows = 0;
  let hasChildRows = 0;
  let hasTransferRows = 0;
  let hasTombstonedRows = 0;
  let tombstoneKeySeen = false;

  for (const t of transactions) {
    if (!Number.isInteger(t.amount)) amountIsInteger = false;
    if (t.is_parent) hasParentRows += 1;
    if (t.parent_id != null) hasChildRows += 1;
    if (t.transfer_id != null) hasTransferRows += 1;
    if (Object.prototype.hasOwnProperty.call(t, 'tombstone')) tombstoneKeySeen = true;
    if (t.tombstone) hasTombstonedRows += 1;
  }

  const result = {
    status: 'ok',
    counts: {
      accounts: accounts.length,
      categoryGroups: categoryGroups.length,
      categories: categories.length,
      payees: payees.length,
      transactions: transactions.length,
    },
    fieldNames: {
      accounts: fieldNamesOf(accounts),
      categoryGroups: fieldNamesOf(categoryGroups),
      categories: fieldNamesOf(categories),
      payees: fieldNamesOf(payees),
      transactions: fieldNamesOf(transactions),
    },
    transactionShape: {
      amountIsInteger,
      hasParentRows,
      hasChildRows,
      hasTransferRows,
      hasTombstonedRows: tombstoneKeySeen ? hasTombstonedRows : 'tombstone not returned',
    },
  };

  console.log(JSON.stringify(result));
} catch (err) {
  failure = err;
} finally {
  try {
    await api.shutdown();
  } catch {
    // Shutdown failure should not mask the probe result.
  }
}

if (failure) {
  fail(stage, failure);
}
