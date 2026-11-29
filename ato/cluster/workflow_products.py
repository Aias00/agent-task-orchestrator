"""Bounded ancestry-preserving bundles; imports publish only after quarantine verification."""
import base64
from contextlib import contextmanager
import fcntl
import os
from pathlib import Path
import tempfile
import subprocess
import threading
import zlib

from ato import config, worktree
from ato.spec import COMMIT_RE, TaskError, canonical_json, require, sha256_bytes, strict_json
from ato.workflows.products import ancestor

MAX_BUNDLE = 32 * 1024 * 1024
CHUNK = 192 * 1024
BUNDLE_FORMAT = 'ato-parent-task-bundle-v1'
MAX_OBJECT_BYTES = 128 * 1024 * 1024
MAX_COMMITS = 4096


def atomic(path, data):
    tmp = None
    try:
        with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as fh:
            tmp = Path(fh.name)
            fh.write(data)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp, path)
        fd = os.open(path.parent, os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
    finally:
        if tmp is not None:
            tmp.unlink(missing_ok=True)


def varint(data, offset, value=0, shift=0, more=True):
    while more:
        require(offset < len(data) and shift < 64, 'INVALID_EVIDENCE')
        byte = data[offset]
        offset += 1
        value |= (byte & 127) << shift
        shift += 7
        more = bool(byte & 128)
    return value, offset


def verify_pack_size(data, hash_bytes):
    """Bound inflate and delta output before Git indexes the untrusted pack."""
    require(data[:4] == b'PACK' and data[4:8] in {b'\x00\x00\x00\x02', b'\x00\x00\x00\x03'},
            'INVALID_EVIDENCE')
    count = int.from_bytes(data[8:12], 'big')
    data = memoryview(data)
    offset, end = 12, len(data) - hash_bytes
    inflated_total = resolved_total = 0
    for _ in range(count):
        require(offset < end, 'INVALID_EVIDENCE')
        first = data[offset]
        kind = (first >> 4) & 7
        require(kind in {1, 2, 3, 4, 6, 7}, 'INVALID_EVIDENCE')
        size, offset = varint(data, offset + 1, first & 15, 4, bool(first & 128))
        inflated_total += size
        require(inflated_total <= MAX_OBJECT_BYTES, 'ARTIFACT_TOO_LARGE')
        if kind == 6:
            # The base offset uses a different value encoding with the same continuation bits.
            _, offset = varint(data, offset)
        elif kind == 7:
            offset += hash_bytes

        inflater = zlib.decompressobj()
        actual, prefix = 0, b''
        while not inflater.eof:
            require(offset < end, 'INVALID_EVIDENCE')
            chunk = data[offset:min(end, offset + 4096)]
            try:
                out = inflater.decompress(chunk, min(65536, size - actual + 1))
            except zlib.error:
                raise TaskError('INVALID_EVIDENCE') from None
            actual += len(out)
            require(actual <= size, 'INVALID_EVIDENCE')
            if kind in {6, 7} and len(prefix) < 20:
                prefix += out[:20 - len(prefix)]
            tail = inflater.unused_data if inflater.eof else inflater.unconsumed_tail
            offset += len(chunk) - len(tail)
        require(actual == size, 'INVALID_EVIDENCE')
        if kind in {6, 7}:
            _, pos = varint(prefix, 0)
            size, _ = varint(prefix, pos)
        resolved_total += size
        require(resolved_total <= MAX_OBJECT_BYTES, 'ARTIFACT_TOO_LARGE')
    require(offset == end, 'INVALID_EVIDENCE')


def verify_object_sizes(repo, commit, base, *, env=None):
    objects = worktree.git_text(repo, 'rev-list', '--objects', '--no-object-names', commit, '^' + base, env=env)
    require(len(objects) <= 8 * 1024 * 1024, 'ARTIFACT_TOO_LARGE')
    if objects:
        sizes, _ = worktree.git_run(repo, 'cat-file', '--batch-check=%(objectsize)',
                                   env=env, input_data=(objects + '\n').encode())
        require(sum(int(size) for size in sizes.splitlines()) <= MAX_OBJECT_BYTES, 'ARTIFACT_TOO_LARGE')


class Bundles:
    def __init__(self, directory):
        self.directory = config.ensure_private_dir(Path(directory))

    def path(self, identity, suffix):
        require(isinstance(identity,str) and len(identity) == 64 and all(c in '0123456789abcdef' for c in identity), 'INVALID_EVIDENCE')
        return self.directory / (identity + suffix)

    def export(self, repo, binding, commit, tree, initial):
        require(COMMIT_RE.fullmatch(commit) and COMMIT_RE.fullmatch(tree) and COMMIT_RE.fullmatch(initial), 'INVALID_EVIDENCE')
        require(ancestor(repo,initial,commit), 'INVALID_EVIDENCE')
        require(worktree.git_text(repo,'rev-parse',commit+'^{tree}') == tree, 'PRODUCT_CHANGED')
        parents = worktree.git_text(repo,'rev-list','--parents','-n','1',commit).split()[1:]
        commits = worktree.git_text(repo,'rev-list','--max-count='+str(MAX_COMMITS+1),commit,'^'+initial).splitlines()
        require(len(commits) <= MAX_COMMITS, 'ARTIFACT_TOO_LARGE')
        if commit != initial:
            verify_object_sizes(repo, commit, initial)
        # Full ancestry is transferred; base is a prerequisite, never a reconstructed patch commit.
        ref = 'refs/ato/bundle-export/' + sha256_bytes(canonical_json(binding))
        worktree.git_run(repo,'update-ref',ref,commit)
        with tempfile.TemporaryDirectory(dir=self.directory) as tmp:
            if commit == initial:
                data = b''
            else:
                process = subprocess.Popen(worktree.git_argv(repo,'bundle','create','-',ref,'^'+initial),
                    env=worktree.GIT_ENV,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL)
                timer = threading.Timer(60,process.kill)
                timer.daemon=True
                timer.start()
                try:
                    data=process.stdout.read(MAX_BUNDLE+1)
                    require(len(data)<=MAX_BUNDLE,'ARTIFACT_TOO_LARGE')
                    require(process.wait(timeout=5)==0,'INVALID_EVIDENCE')
                finally:
                    timer.cancel()
                    if process.poll() is None:
                        process.kill()
                        process.wait()
                    process.stdout.close()
        manifest = dict(format=BUNDLE_FORMAT, binding=binding, commit=commit, tree=tree,
                        initial_base=initial, parents=parents, commits=sorted(commits),
                        bytes=len(data), sha256=sha256_bytes(data), ref=ref)
        identity = sha256_bytes(canonical_json(manifest))
        atomic(self.path(identity,'.bundle'),data)
        atomic(self.path(identity,'.json'),canonical_json(manifest))
        return dict(bundle_id=identity, manifest=manifest)

    def read(self, identity, offset):
        manifest = strict_json(self.path(identity,'.json').read_bytes())
        require(sha256_bytes(canonical_json(manifest)) == identity, 'INVALID_EVIDENCE')
        require(type(offset) is int and 0 <= offset <= manifest['bytes'], 'USAGE')
        with self.path(identity,'.bundle').open('rb') as fh:
            fh.seek(offset)
            data = fh.read(CHUNK)
        return dict(bundle_id=identity, offset=offset, data=base64.b64encode(data).decode(),
                    sha256=sha256_bytes(data), next_offset=offset+len(data) if offset+len(data)<manifest['bytes'] else None)

    @contextmanager
    def lock(self, identity):
        fd = os.open(self.path(identity, '.lock'), os.O_CREAT | os.O_RDWR, 0o600)
        with os.fdopen(fd, 'rb') as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                raise TaskError('BUSY') from None
            yield

    def require_available(self, repo, identity, manifest, *, exported=False):
        marker = self.path(identity, '.json' if exported else '.published.json')
        if exported:
            ref = 'refs/ato/bundle-export/' + sha256_bytes(canonical_json(manifest['binding']))
            require(manifest['ref'] == ref, 'INVALID_EVIDENCE')
        else:
            ref = 'refs/ato/workflow-imports/' + identity
        try:
            require(marker.is_file() and strict_json(marker.read_bytes(), 'INVALID_EVIDENCE') == manifest
                    and sha256_bytes(canonical_json(manifest)) == identity, 'INVALID_EVIDENCE')
            require(worktree.git_text(repo, 'rev-parse', '--verify', ref) == manifest['commit']
                    and worktree.git_text(repo, 'rev-parse', ref + '^{tree}') == manifest['tree'],
                    'INVALID_EVIDENCE')
        except (OSError, ValueError, subprocess.TimeoutExpired):
            raise TaskError('INVALID_EVIDENCE') from None

    def receive(self, identity, manifest, offset, encoded, checksum):
        require(sha256_bytes(canonical_json(manifest)) == identity and manifest.get('format') == BUNDLE_FORMAT, 'INVALID_EVIDENCE')
        require(type(manifest['bytes']) is int and 0 <= manifest['bytes'] <= MAX_BUNDLE, 'ARTIFACT_TOO_LARGE')
        require(type(offset) is int and 0 <= offset <= manifest['bytes'] and isinstance(encoded,str) and len(encoded) <= CHUNK*4//3+4, 'USAGE')
        try:
            data = base64.b64decode(encoded,validate=True)
        except ValueError:
            raise TaskError('INVALID_EVIDENCE') from None
        end = offset + len(data)
        require(len(data) <= CHUNK and sha256_bytes(data) == checksum and end <= manifest['bytes'], 'INVALID_EVIDENCE')
        path = self.path(identity, '.partial')
        with self.lock(identity):
            current = path.stat().st_size if path.exists() else 0
            if current > manifest['bytes'] or offset > current:
                path.unlink(missing_ok=True)
                require(offset == 0, 'INVALID_EVIDENCE')
                current = 0
            if offset < current:
                with path.open('r+b') as fh:
                    fh.seek(offset)
                    overlap = fh.read(min(current - offset, len(data)))
                    if data.startswith(overlap):
                        data = data[len(overlap):]
                        if not data:
                            return {'received': current}
                    else:
                        fh.truncate(offset)
                        current = offset
            with path.open('ab') as fh:
                fh.write(data)
                fh.flush()
                os.fsync(fh.fileno())
            return {'received': current + len(data)}

    def publish(self, repo, identity, manifest):
        require(sha256_bytes(canonical_json(manifest)) == identity
                and manifest.get('format') == BUNDLE_FORMAT, 'INVALID_EVIDENCE')
        require(type(manifest['bytes']) is int and 0 <= manifest['bytes'] <= MAX_BUNDLE, 'ARTIFACT_TOO_LARGE')
        path = self.path(identity, '.partial')
        with self.lock(identity):
            try:
                if self.path(identity, '.published.json').exists():
                    try:
                        self.require_available(repo, identity, manifest)
                        return {'commit': manifest['commit'], 'tree': manifest['tree'], 'bundle_id': identity}
                    except TaskError:
                        pass  # Rebuild the import from the staged bundle if the ref is gone.
                require(path.is_file() and path.stat().st_size == manifest['bytes'] <= MAX_BUNDLE, 'INVALID_EVIDENCE')
                require(sha256_bytes(path.read_bytes()) == manifest['sha256'], 'INVALID_EVIDENCE')
                return self._publish(repo, identity, manifest, path)
            except (OSError, ValueError, subprocess.TimeoutExpired):
                raise TaskError('INVALID_EVIDENCE') from None
            finally:
                path.unlink(missing_ok=True)
                self.path(identity, '.incoming.json').unlink(missing_ok=True)

    def _publish(self, repo, identity, manifest, path):
        base, commit, tree = (manifest[k] for k in ('initial_base','commit','tree'))
        require(all(isinstance(x,str) and COMMIT_RE.fullmatch(x) for x in (base,commit,tree)), 'INVALID_EVIDENCE')
        require(manifest['ref'] == 'refs/ato/bundle-export/'+sha256_bytes(canonical_json(manifest['binding'])), 'INVALID_EVIDENCE')
        if commit == base:
            require(manifest['bytes'] == 0 and worktree.git_text(repo,'rev-parse',base+'^{tree}') == tree, 'INVALID_EVIDENCE')
            require(manifest['commits']==[] and manifest['parents']==worktree.git_text(repo,'rev-list','--parents','-n','1',base).split()[1:],'INVALID_EVIDENCE')
        else:
            with tempfile.TemporaryDirectory(prefix='quarantine-',dir=self.directory) as tmp:
                q = Path(tmp)
                fmt = worktree.git_text(repo,'rev-parse','--show-object-format')
                worktree.git_run(q,'init','--bare','--object-format='+fmt)
                objects = worktree.git_text(repo,'rev-parse','--path-format=absolute','--git-path','objects')
                (q/'objects'/'info'/'alternates').write_text(objects+'\n')
                env = {**worktree.GIT_ENV,'GIT_ALTERNATE_OBJECT_DIRECTORIES':objects}
                # Bundle prerequisites are constrained before Git sees the pack.
                with path.open('rb') as fh:
                    header = []
                    for _ in range(MAX_COMMITS+8):
                        line = fh.readline(4096)
                        require(len(line)<4096,'INVALID_EVIDENCE')
                        if line == b'\n':
                            break
                        require(line, 'INVALID_EVIDENCE')
                        header.append(line.decode('utf-8'))
                    else:
                        require(False,'INVALID_EVIDENCE')
                    pack = fh.read(MAX_BUNDLE)
                require(header and header[0].strip() in {'# v2 git bundle', '# v3 git bundle'}, 'INVALID_EVIDENCE')
                prerequisites = [line[1:].split() for line in header if line.startswith('-')]
                require(all(prerequisites), 'INVALID_EVIDENCE')
                prerequisites = [fields[0] for fields in prerequisites]
                # Git may list several boundary commits when the base has merges. Each must be an ancestor of base.
                require(all(COMMIT_RE.fullmatch(p) and ancestor(repo,p,base) for p in prerequisites), 'INVALID_EVIDENCE')
                advertised = [line.strip() for line in header if not line.startswith(('#','-','@'))]
                require(advertised == [commit+' '+manifest['ref']], 'INVALID_EVIDENCE')
                verify_pack_size(pack, 32 if fmt == 'sha256' else 20)
                worktree.git_run(q,'bundle','verify',str(path),env=env)
                worktree.git_run(q,'bundle','unbundle',str(path),env=env)
                require(worktree.git_text(q,'rev-parse',commit+'^{tree}',env=env) == tree,'INVALID_EVIDENCE')
                parents = worktree.git_text(q,'rev-list','--parents','-n','1',commit,env=env).split()[1:]
                commits = worktree.git_text(q,'rev-list','--max-count='+str(MAX_COMMITS+1),commit,'^'+base,env=env).splitlines()
                require(parents == manifest['parents'] and sorted(commits) == manifest['commits'] and len(commits)<=MAX_COMMITS,'INVALID_EVIDENCE')
                require(worktree.git_run(q,'merge-base','--is-ancestor',base,commit,env=env,allowed=(0,1))[1] == 0,'INVALID_EVIDENCE')
                verify_object_sizes(q, commit, base, env=env)
                worktree.git_run(q,'fsck','--strict','--no-reflogs',commit,env=env,timeout=60)
                # Fetch only the verified closure from this private local path. No caller-selected URL/refspec.
                worktree.git_run(q,'update-ref','refs/ato/verified',commit,env=env)
                fetch_env = {**worktree.GIT_ENV,'GIT_ALLOW_PROTOCOL':'file'}
                worktree.git_run(repo,'-c','protocol.file.allow=always','fetch','--no-tags','--no-write-fetch-head',str(q),
                                 'refs/ato/verified:refs/ato/workflow-imports/'+identity,env=fetch_env,timeout=60)
        require(worktree.git_text(repo,'rev-parse',commit+'^{tree}') == tree,'INVALID_EVIDENCE')
        worktree.git_run(repo,'update-ref','refs/ato/workflow-imports/'+identity,commit)
        atomic(self.path(identity,'.published.json'),canonical_json(manifest))
        return {'commit':commit,'tree':tree,'bundle_id':identity}
