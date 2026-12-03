// Read-only export of the Actual Budget file to a private JSON file.
// Writes to the path given by --out instead of stdout, because the library
// logs to stdout. Errors carry only a stage name, never a message.
// Calls only: init, downloadBudget, getAccounts, getCategoryGroups,
// getCategories, getPayees, getTransactions, getPreferences, shutdown.
// Only a fixed allowlist of preference keys is ever exported.
// Usage: node export.mjs --out <absolute path> [--start YYYY-MM-DD]

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import * as api from '@actual-app/api';

const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(scriptDir, '..', '..');
const envPath = path.join(repoRoot, '.env.local');

const USAGE = 'usage: node export.mjs --out <absolute path> [--start YYYY-MM-DD]';

// The only preference keys written to the export.
const PREFERENCE_KEYS = [
  'defaultCurrencyCode',
  'numberFormat',
  'currencySymbolPosition',
  'currencySpaceBetweenAmountAndSymbol',
  'dateFormat',
];

function usageExit() {
  console.error(USAGE);
  process.exit(2);
}

// Parse arguments. No argument value is ever echoed back.
let outPath = null;
let start = '1900-01-01';
const argv = process.argv.slice(2);
for (let i = 0; i < argv.length; i += 1) {
  const arg = argv[i];
  if (arg === '--out') {
    const value = argv[i + 1];
    if (value === undefined || value.startsWith('--')) usageExit();
    outPath = value;
    i += 1;
  } else if (arg === '--start') {
    const value = argv[i + 1];
    if (value === undefined || value.startsWith('--')) usageExit();
    start = value;
    i += 1;
  } else {
    usageExit();
  }
}

if (!outPath || !path.isAbsolute(outPath)) usageExit();
if (!/^\d{4}-\d{2}-\d{2}$/.test(start)) usageExit();

try {
  process.loadEnvFile(envPath);
} catch (err) {
  if (err?.code !== 'ENOENT') {
    emitError('init');
    process.exit(1);
  }
  // No .env.local: fall through; required vars may still come from the process env.
}

const serverURL = process.env.ACTUAL_SERVER_URL ?? '';
const password = process.env.ACTUAL_PASSWORD ?? '';
const syncId = process.env.ACTUAL_SYNC_ID ?? '';
const encryption = process.env.ACTUAL_ENCRYPTION_PASSWORD ?? '';
const dataDirRaw = process.env.ACTUAL_DATA_DIR || path.join('data', 'actual-cache');
const dataDir = path.resolve(repoRoot, dataDirRaw);

// Error output carries the stage only. No message, no name, no values.
function emitError(stage) {
  const line = JSON.stringify({ version: 1, status: 'error', stage });
  try {
    fs.writeFileSync(outPath, line, { mode: 0o600 });
    fs.chmodSync(outPath, 0o600);
  } catch {
    // Output path not writable: stdout line below is still emitted.
  }
  console.log(line);
}

let stage = 'init';
let failed = false;
try {
  if (!serverURL || !password || !syncId) {
    throw new Error('missing required configuration');
  }

  fs.mkdirSync(dataDir, { recursive: true });
  await api.init({ dataDir, serverURL, password });

  stage = 'download';
  await api.downloadBudget(syncId, encryption ? { password: encryption } : undefined);

  stage = 'read';
  const accounts = await api.getAccounts();
  const categoryGroups = await api.getCategoryGroups();
  const categories = await api.getCategories();
  const payees = await api.getPayees();

  // Read-only. A failure here must not fail the export, so it is isolated.
  let preferences = null;
  try {
    const prefs = await api.getPreferences();
    preferences = {};
    for (const key of PREFERENCE_KEYS) {
      if (prefs && Object.prototype.hasOwnProperty.call(prefs, key)) {
        preferences[key] = prefs[key];
      }
    }
  } catch {
    preferences = null;
  }

  const transactions = [];
  for (const account of accounts) {
    const rows = await api.getTransactions(account.id, start);
    for (const row of rows) {
      if (row.accountId == null) row.accountId = account.id;
      transactions.push(row);
    }
  }

  stage = 'write';
  const payload = {
    version: 1,
    status: 'ok',
    exportedAt: new Date().toISOString(),
    accounts,
    categoryGroups,
    categories,
    payees,
    preferences,
    transactions,
  };
  fs.writeFileSync(outPath, JSON.stringify(payload), { mode: 0o600 });
  fs.chmodSync(outPath, 0o600);
} catch {
  failed = true;
} finally {
  try {
    await api.shutdown();
  } catch {
    // Shutdown failure should not mask the export result.
  }
}

if (failed) {
  emitError(stage);
  process.exit(1);
}

console.log(JSON.stringify({ status: 'ok' }));
