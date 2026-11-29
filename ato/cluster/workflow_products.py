"""Bounded ancestry-preserving bundles; imports publish only after quarantine verification."""
import base64
import os
from pathlib import Path
import tempfile
import subprocess
import threading

from ato import config, worktree
from ato.spec import COMMIT_RE, canonical_json, require, sha256_bytes, strict_json
from ato.workflows.products import ancestor

MAX_BUNDLE = 32 * 1024 * 1024
CHUNK = 192 * 1024
BUNDLE_FORMAT = 'ato-parent-task-bundle-v1'
MAX_OBJECT_BYTES = 128 * 1024 * 1024
MAX_COMMITS = 4096


def atomic(path, data):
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

    def receive(self, identity, manifest, offset, encoded, checksum):
        require(sha256_bytes(canonical_json(manifest)) == identity and manifest.get('format') == BUNDLE_FORMAT, 'INVALID_EVIDENCE')
        require(type(manifest['bytes']) is int and 0 <= manifest['bytes'] <= MAX_BUNDLE, 'ARTIFACT_TOO_LARGE')
        require(type(offset) is int and 0 <= offset <= manifest['bytes'] and isinstance(encoded,str) and len(encoded) <= CHUNK*4//3+4, 'USAGE')
        try:
            data = base64.b64decode(encoded,validate=True)
        except ValueError:
            require(False,'INVALID_EVIDENCE')
        require(len(data) <= CHUNK and sha256_bytes(data) == checksum and offset+len(data) <= manifest['bytes'], 'INVALID_EVIDENCE')
        path = self.path(identity,'.partial')
        current = path.stat().st_size if path.exists() else 0
        require(offset <= current, 'INVALID_EVIDENCE')
        if offset < current:
            with path.open('rb') as fh:
                fh.seek(offset)
                require(fh.read(len(data)) == data, 'INVALID_EVIDENCE')
        else:
            with path.open('ab') as fh:
                fh.write(data)
                fh.flush()
                os.fsync(fh.fileno())
        atomic(self.path(identity,'.incoming.json'),canonical_json(manifest))
        return {'received': path.stat().st_size}

    def publish(self, repo, identity, manifest):
        require(sha256_bytes(canonical_json(manifest)) == identity, 'INVALID_EVIDENCE')
        path = self.path(identity,'.partial')
        require(path.exists() and path.stat().st_size == manifest['bytes'] <= MAX_BUNDLE, 'INVALID_EVIDENCE')
        require(sha256_bytes(path.read_bytes()) == manifest['sha256'], 'INVALID_EVIDENCE')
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
                        header.append(line.decode('utf-8',errors='replace'))
                    else:
                        require(False,'INVALID_EVIDENCE')
                prerequisites = [line[1:].split()[0] for line in header if line.startswith('-')]
                # Git may list several boundary commits when the base has merges. Each must be an ancestor of base.
                require(all(COMMIT_RE.fullmatch(p) and ancestor(repo,p,base) for p in prerequisites), 'INVALID_EVIDENCE')
                advertised = [line.strip() for line in header if not line.startswith(('#','-','@'))]
                require(advertised == [commit+' '+manifest['ref']], 'INVALID_EVIDENCE')
                worktree.git_run(q,'bundle','verify',str(path),env=env)
                worktree.git_run(q,'bundle','unbundle',str(path),env=env)
                require(worktree.git_text(q,'rev-parse',commit+'^{tree}',env=env) == tree,'INVALID_EVIDENCE')
                parents = worktree.git_text(q,'rev-list','--parents','-n','1',commit,env=env).split()[1:]
                commits = worktree.git_text(q,'rev-list','--max-count='+str(MAX_COMMITS+1),commit,'^'+base,env=env).splitlines()
                require(parents == manifest['parents'] and sorted(commits) == manifest['commits'] and len(commits)<=MAX_COMMITS,'INVALID_EVIDENCE')
                require(worktree.git_run(q,'merge-base','--is-ancestor',base,commit,env=env,allowed=(0,1))[1] == 0,'INVALID_EVIDENCE')
                objects_text = worktree.git_text(q,'rev-list','--objects',commit,'^'+base,env=env)
                require(len(objects_text) <= 8*1024*1024,'ARTIFACT_TOO_LARGE')
                sizes,_ = worktree.git_run(q,'cat-file','--batch-check=%(objectsize)',env=env,
                                          input_data=('\n'.join(x.split()[0] for x in objects_text.splitlines())+'\n').encode())
                require(sum(int(x) for x in sizes.splitlines()) <= MAX_OBJECT_BYTES,'ARTIFACT_TOO_LARGE')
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
