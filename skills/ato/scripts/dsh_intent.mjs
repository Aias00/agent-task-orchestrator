// Private, controller-side request journal. Requires Node.js 22.13 or later.
import { lstatSync, readFileSync, closeSync, openSync, constants } from 'node:fs';
import { dirname, isAbsolute } from 'node:path';
import { randomUUID } from 'node:crypto';
import { DatabaseSync } from 'node:sqlite';

const validTaskID = (value) => typeof value === 'string' && /^task-[a-f0-9]{32}$/.test(value);
const requestID = /^(submit|stop|resume|resolve)-[a-f0-9]{32}$/;
const operations = ['submit', 'stop', 'resume', 'resolve'];
function requireValue(ok, message) {
  if (!ok) throw new Error(message);
}

function checkPrivate(path, directory) {
  const info = lstatSync(path);
  requireValue(
    (directory ? info.isDirectory() : info.isFile()) &&
      info.uid === process.getuid() &&
      !(info.mode & 0o077),
    'Store paths must be private and owned by the current user',
  );
}

function outputRow(row) {
  const { arguments: args, ...metadata } = row;
  // Splice previously validated JSON to preserve large integer arguments on replay.
  return JSON.stringify(metadata).slice(0, -1) + ',"arguments":' + args + '}';
}

function record(db, row, receipt) {
  if (receipt === null) {
    db.prepare("UPDATE intents SET outcome='unknown' WHERE request_id=? AND outcome='prepared'").run(
      row.request_id,
    );
    return;
  }
  requireValue(
    receipt &&
      Object.keys(receipt).every(key => ['data', 'error', 'ok', 'schema_version', 'ingress_id', 'ingress_state'].includes(key)) &&
      (!Object.hasOwn(receipt, 'ingress_id') || (typeof receipt.ingress_id === 'string' && /^ingress-[a-f0-9]{32}$/.test(receipt.ingress_id))) &&
      (!Object.hasOwn(receipt, 'ingress_state') || (receipt.ingress_id && receipt.ingress_state === 'unconfirmed')) &&
      receipt.schema_version === 1,
    'Expected a schema_version 1 envelope',
  );
  let outcome,
    id,
    code = null;
  if (receipt.ok === true && receipt.error === null && validTaskID(receipt.data?.task_id)) {
    id = receipt.data.task_id;
    outcome = 'resolved';
  } else {
    const error = receipt.error;
    requireValue(
      receipt.ok === false &&
        receipt.data === null &&
        error &&
        Object.keys(error).sort().join(',') === 'code,message,task_id' &&
        typeof error.message === 'string' &&
        typeof error.code === 'string' &&
        /^[A-Z][A-Z0-9_]*$/.test(error.code) &&
        (error.task_id === null || validTaskID(error.task_id)),
      'Invalid ATO error envelope',
    );
    id = error.task_id;
    code = error.code;
    outcome = ['REQUEST_UNRESOLVED', 'IDEMPOTENCY_CONFLICT'].includes(code)
      ? 'unresolved'
      : ['BODY_TOO_LARGE', 'CLUSTER_UNAVAILABLE', 'INTERNAL_ERROR'].includes(code)
        ? 'unknown'
        : 'resolved';
    if (outcome === 'resolved' && ['unknown', 'unresolved'].includes(row.outcome))
      outcome = row.outcome;
  }
  if (row.outcome === 'resolved' || (row.outcome === 'unresolved' && outcome === 'unknown')) return;
  db.prepare('UPDATE intents SET outcome=?,task_id=?,error_code=? WHERE request_id=?').run(
    outcome,
    id ?? row.task_id,
    code,
    row.request_id,
  );
}

function run(argv) {
  const [option, file, action, ...args] = argv;
  const arity = { prepare: 3, list: 0, record: 1, show: 1 };
  requireValue(
    option === '--store' &&
      isAbsolute(file) &&
      Object.hasOwn(arity, action) &&
      args.length === arity[action],
    'Usage: dsh_intent --store ABSOLUTE_PATH prepare SERVICE PRINCIPAL OPERATION | list | show KEY | record KEY',
  );
  process.umask(0o077);
  checkPrivate(dirname(file), true);
  try {
    checkPrivate(file, false);
  } catch (error) {
    if (error.code !== 'ENOENT' || action !== 'prepare') throw error;
    try {
      closeSync(openSync(file, constants.O_CREAT | constants.O_EXCL | constants.O_WRONLY, 0o600));
    } catch (creation) {
      if (creation.code !== 'EEXIST') throw creation;
    }
    checkPrivate(file, false);
  }
  const write = action === 'prepare' || action === 'record';
  const db = new DatabaseSync(file, { readOnly: !write });
  try {
    db.exec('PRAGMA busy_timeout=10000; PRAGMA synchronous=EXTRA');
    let input, value;
    if (write) {
      input = readFileSync(0, 'utf8');
      value = JSON.parse(input);
      const duplicate = db
        .prepare('SELECT 1 FROM json_tree(?) GROUP BY parent,key HAVING count(*)>1 LIMIT 1')
        .get(input);
      requireValue(!duplicate, 'Duplicate JSON key');
    }
    db.exec(write ? 'BEGIN IMMEDIATE' : 'BEGIN');
    let result;
    if (action === 'prepare') {
      const [service, principal, operation] = args;
      requireValue(service.trim() !== '' && principal.trim() !== '', 'Expected service and principal identities');
      requireValue(
        operations.includes(operation) &&
          value &&
          !Array.isArray(value) &&
          typeof value === 'object' &&
          !Object.hasOwn(value, 'request_id') &&
          (operation === 'submit' || validTaskID(value.task_id)),
        'Invalid operation arguments',
      );
      const id = operation + '-' + randomUUID().replaceAll('-', '');
      const doc = db.prepare("SELECT json_insert(?, '$.request_id', ?) AS args").get(input, id).args;
      db.exec(
        'CREATE TABLE IF NOT EXISTS intents (request_id TEXT PRIMARY KEY, service TEXT NOT NULL, principal TEXT NOT NULL, operation TEXT NOT NULL, arguments TEXT NOT NULL, outcome TEXT NOT NULL, task_id TEXT, error_code TEXT)',
      );
      db.prepare("INSERT INTO intents VALUES (?,?,?,?,?,'prepared',?,NULL)").run(
        id,
        service,
        principal,
        operation,
        doc,
        value.task_id ?? null,
      );
      result = outputRow({ request_id: id, arguments: doc });
    } else if (action === 'list') {
      result = JSON.stringify(
        db
          .prepare(
            'SELECT request_id,service,principal,operation,outcome,task_id,error_code FROM intents ORDER BY rowid DESC',
          )
          .all(),
      );
    } else {
      requireValue(requestID.test(args[0]), 'Invalid controller request_id');
      const find = db.prepare('SELECT * FROM intents WHERE request_id=?');
      const row = find.get(args[0]);
      requireValue(row, 'Intent not found');
      if (action === 'record') {
        if (value !== null) {
          const { kind } = db.prepare("SELECT json_type(?, '$.schema_version') AS kind").get(input);
          requireValue(kind === 'integer', 'Expected integer schema_version');
        }
        record(db, row, value);
      }
      result = outputRow(find.get(args[0]));
    }
    db.exec('COMMIT');
    console.log(result);
  } finally {
    db.close();
  }
}
try {
  run(process.argv.slice(2));
} catch (error) {
  console.error('Intent store:', error.message);
  process.exitCode = 1;
}
