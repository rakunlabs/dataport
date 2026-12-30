import { test } from 'node:test';
import assert from 'node:assert/strict';
import { importNotebook } from './notebookImport.ts';

const connections = [{ id: 'source', name: 'legacy-source' }, { id: 'target', name: 'legacy-target' }];
const saz = (mode) => ({ name: 'Saz migration', path: 'migration', content: { cells: [{ id: 'old', path: 'transfer', db_type: 'legacy-source', content: 'SELECT id FROM source', enabled: true, mode }] } });
const transfer = (map_type) => ({ enabled: true, name: 'transfer', db_type: 'legacy-target', table: 'public.target', batch: 100, map_type });

test('native JSON preserves timeout and normalizes optional collections', () => {
  const note = importNotebook({ document: { cells: [{ connection_id: 'source', sql: 'SELECT 1', timeout_sec: 30, dependencies: null }] } }, connections);
  assert.equal(note.document.cells[0].timeout_sec, 30);
  assert.deepEqual(note.document.cells[0].dependencies, []);
  assert.deepEqual(note.document.parameters, []);
});
test('Saz wrapper, connection names, destination mappings and unmapped columns', () => {
  const raw = saz(transfer({ enabled: true, destination: { id: { type: 'string', nullable: true } } }));
  const cell = importNotebook({ data: raw }, connections).document.cells[0];
  assert.equal(cell.connection_id, 'source'); assert.equal(cell.transfer.connection_id, 'target');
  assert.equal(cell.transfer.keep_unmapped, true); assert.equal(cell.transfer.schema, 'public'); assert.equal(cell.transfer.table, 'target');
  assert.deepEqual(cell.transfer.mappings[0], { source: 'id', target: 'id', source_type: undefined, type: 'string', nullable: true, template: '', encoding: '' });
});
test('source scan and destination conversions combine into one mapping', () => {
  const cell = importNotebook(saz(transfer({ enabled: true, column: { id: { type: 'number', nullable: false }, born: { type: 'date', nullable: true } }, destination: { id: { type: 'string', nullable: true, template: { enabled: true, value: '{{ . }}' } } } })), connections).document.cells[0];
  const byName = Object.fromEntries(cell.transfer.mappings.map((m) => [m.source, m]));
  assert.equal(byName.id.source_type, 'number'); assert.equal(byName.id.type, 'string'); assert.equal(byName.id.template, '{{ . }}'); assert.equal(byName.id.nullable, true);
  assert.equal(byName.born.source_type, 'date'); assert.equal(byName.born.type, ''); assert.equal(byName.born.nullable, true);
  assert.throws(() => importNotebook(saz(transfer({ enabled: true, column: { id: { type: 'uuid' } } })), connections), /unsupported source type/);
});
test('unsupported encoding is rejected; skip without a message skips every row error', () => {
  assert.throws(() => importNotebook(saz(transfer({ enabled: true, destination: { id: { encoding: { enabled: true, coding: 'UTF-16' } } } })), connections), /unsupported source encoding/);
  const raw = saz(transfer({ enabled: false })); raw.content.cells[0].mode.skip_error = { enabled: true, message: '' };
  const tr = importNotebook(raw, connections).document.cells[0].transfer;
  assert.equal(tr.skip_all, true); assert.equal(tr.skip_error, '');
  raw.content.cells[0].mode.skip_error = { enabled: true, message: 'duplicate key' };
  const matched = importNotebook(raw, connections).document.cells[0].transfer;
  assert.equal(matched.skip_all, false); assert.equal(matched.skip_error, 'duplicate key');
});
test('HTTP cells keep their settings and drop unknown connections', () => {
  const cells = [
    { path: 'service', connection_id: 'target', request: { path: '/v1/items', rows: 'items', paging: { type: 'link', start: 0 } } },
    { path: 'guard', check: { from: 'extra', max: 5 } },
    { path: 'extra', compare: { left: 'service', right: 'source', keys: ['id'] } },
    { path: 'push', write: true, sink: { connection_id: 'elsewhere', from: 'extra', method: 'POST', path: '/v1/x', body: '', batch: 1 } },
  ];
  const [service, guard, extra, push] = importNotebook({ document: { cells } }, connections).document.cells;
  assert.equal(service.request.rows, 'items'); assert.equal(service.sql, '');
  assert.equal(service.request.paging.type, 'link'); assert.equal(guard.check.max, 5);
  assert.deepEqual(extra.compare.keys, ['id']);
  assert.equal(push.sink.connection_id, ''); assert.equal(push.sink.from, 'extra');
});
