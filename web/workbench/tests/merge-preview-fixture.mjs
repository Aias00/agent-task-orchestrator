export const base = '1'.repeat(40), left = '2'.repeat(40), right = '3'.repeat(40);
export const pair = { preview_mode: 'pair', left, right, base_oid: base };
export const ordered = { preview_mode: 'ordered_dependencies' };
export const clean = { paths_complete: true, shared_files: [], conflict_files: [], auto_mergeable_files: [] };
const commits = [left, right];
const meta = {
   stale: false, cached: false, complete: true, base_oid: base, previewed_at: '2026-01-01T00:00:00Z',
   repository: 'a'.repeat(64), preview_fingerprint: 'c'.repeat(64), policy_sha256: 'd'.repeat(64), algorithm_version: 'merge-tree-ort-v2',
};
const conflict = {
   status: 'conflict', ...clean, shared_files: ['src/new\nline'], conflict_files: ['src/new\nline'],
};
export const pairReport = {
   ...meta, ...conflict, mode: 'pair',
   candidates: commits.map(commit_oid => ({ commit_oid, generation: 0, source: 'explicit' })),
   steps: [{ ...conflict, base_oid: base, left_oid: left, right_oid: right }],
};
export const cleanPair = {
   ...meta, ...clean, mode: 'pair', status: 'clean', candidates: pairReport.candidates,
   steps: [{ ...clean, base_oid: base, left_oid: left, right_oid: right, status: 'clean', tree_oid: '4'.repeat(40) }],
};

const incomplete = { ...conflict, paths_complete: false, auto_mergeable_files: null };
export const reserved = { right_oid: right, paths_complete: false, shared_files: null, conflict_files: null, auto_mergeable_files: null };
export const stopped = {
   ...meta, ...incomplete, mode: ordered.preview_mode, complete: false, integration_id: 'task-' + '0'.repeat(32),
   candidates: commits.map((commit_oid, i) => ({
      commit_oid, generation: 2, source: 'product', tree_oid: 'a'.repeat(40),
      task_id: 'task-' + String(i).repeat(32), child: 'member' + i, product_id: 'product-' + String(i).repeat(64),
   })),
   steps: [{ ...incomplete, right_oid: left, left_oid: base, base_oid: base }, { ...reserved, status: 'not_previewed' }],
};
export const orderedClean = {
   ...stopped, ...clean, status: 'clean', complete: true,
   steps: commits.map((right_oid, i) => ({ ...clean, status: 'clean', right_oid, base_oid: base,
      left_oid: i === 0 ? base : '5'.repeat(40), tree_oid: '4'.repeat(40), temporary_commit_oid: (5 + i).toString().repeat(40) })),
};
