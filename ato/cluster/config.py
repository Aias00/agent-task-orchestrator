"""Administrator-owned cluster policy. No user argument can select a URL or local path."""
from __future__ import annotations

from dataclasses import dataclass, field
import hashlib
import os
from pathlib import Path
import re
from types import MappingProxyType
from urllib.parse import urlsplit

from ato.server.config import Principal, ServerConfig, _TOKEN_ENV, boundary, token_secret
from ato.spec import ALIAS_RE, TaskError, canonical_json, normalize_repository, read_regular_file, require, strict_json


def name(value):
    require(isinstance(value, str) and ALIAS_RE.fullmatch(value) is not None, "INVALID_SERVER_CONFIG")
    return value


def secret(env):
    return token_secret(env, re.compile(r"ATO_CLUSTER_[A-Z0-9_]+\Z"))


def endpoint(value, allow_http=False):
    require(isinstance(value, str), "INVALID_SERVER_CONFIG")
    require(not any(ord(c) < 33 or ord(c) == 127 for c in value), "INVALID_SERVER_CONFIG")
    parsed = urlsplit(value)
    require(parsed.port is None or 1 <= parsed.port <= 65535, "INVALID_SERVER_CONFIG")
    require(parsed.scheme == "https" or (allow_http and parsed.scheme == "http"), "INVALID_SERVER_CONFIG")
    require(bool(parsed.hostname) and not parsed.username and not parsed.password
            and parsed.path in {"", "/"} and not parsed.query and not parsed.fragment,
            "INVALID_SERVER_CONFIG")
    return value.rstrip("/")


def database(raw):
    env = raw.get("dsn_env")
    require(isinstance(env, str) and re.fullmatch(r"ATO_CLUSTER_[A-Z0-9_]+", env) is not None,
            "INVALID_SERVER_CONFIG")
    require(bool(os.environ.get(env)), "INVALID_SERVER_CONFIG")
    return os.environ[env], env


def immutable(value):
    if isinstance(value, dict):
        return MappingProxyType({key: immutable(item) for key, item in value.items()})
    if isinstance(value, list):
        return tuple(immutable(item) for item in value)
    return value


@dataclass(frozen=True)
class ClusterConfig(ServerConfig):
    cluster_id: str = ""
    dsn: str = field(default="", repr=False)
    nodes: dict = field(default_factory=dict, repr=False)
    grants: dict = field(default_factory=dict)
    policy: dict = field(default_factory=dict, repr=False)
    policy_sha256: str = ""
    lease_seconds: int = 60

    @classmethod
    def load(cls, path):
        try:
            raw = strict_json(read_regular_file(path, limit=65536)[1])
            require(set(raw) <= {"cluster_id", "dsn_env", "nodes", "principals", "allowed_hosts",
                                 "allowed_origins", "max_body_bytes", "stdio_principal", "lease_seconds"},
                    "INVALID_SERVER_CONFIG")
            cluster_id = name(raw["cluster_id"])
            dsn, dsn_env = database(raw)
            require(isinstance(raw["nodes"], dict) and raw["nodes"], "INVALID_SERVER_CONFIG")
            nodes, node_policy, envs = {}, {}, {dsn_env}
            for nid, item in raw["nodes"].items():
                name(nid)
                require(isinstance(item, dict) and {"url", "token_env", "repositories", "capacity"} <= item.keys()
                        <= {"url", "token_env", "repositories", "capacity", "allow_http", "ca_file"}, "INVALID_SERVER_CONFIG")
                require(type(item.get("allow_http", False)) is bool, "INVALID_SERVER_CONFIG")
                url = endpoint(item["url"], item.get("allow_http", False))
                token = secret(item["token_env"])
                require(hashlib.sha256(token.encode()).hexdigest() not in {n["token_sha256"] for n in node_policy.values()},
                        "INVALID_SERVER_CONFIG")
                envs.add(item["token_env"])
                require(isinstance(item["repositories"], list) and bool(item["repositories"]), "INVALID_SERVER_CONFIG")
                repos = sorted({name(alias) for alias in item["repositories"]})
                capacity = item["capacity"]
                require(type(capacity) is int and 1 <= capacity <= 1024, "INVALID_SERVER_CONFIG")
                ca = item.get("ca_file")
                require(ca is None or (isinstance(ca, str) and Path(ca).is_absolute()), "INVALID_SERVER_CONFIG")
                nodes[nid] = {**item, "url": url, "token": token, "repositories": repos}
                node_policy[nid] = {"url": url, "token_sha256": hashlib.sha256(token.encode()).hexdigest(),
                                    "repositories": repos, "capacity": capacity}
            require(isinstance(raw["principals"], dict) and raw["principals"], "INVALID_SERVER_CONFIG")
            principals, hashes, grants, policy_principals = {}, {}, {}, {}
            for pid, item in raw["principals"].items():
                name(pid)
                require(isinstance(item, dict) and set(item) == {"token_env", "grants", "scopes"}, "INVALID_SERVER_CONFIG")
                token_env = item["token_env"]
                token = token_secret(token_env, _TOKEN_ENV)
                digest = hashlib.sha256(token.encode()).digest()
                require(digest not in hashes.values()
                        and digest.hex() not in {n["token_sha256"] for n in node_policy.values()}, "INVALID_SERVER_CONFIG")
                require(isinstance(item["scopes"], list), "INVALID_SERVER_CONFIG")
                scopes = frozenset(item["scopes"])
                require(scopes and scopes <= {"read", "control", "human", "maintain"} and not {"control", "human"} <= scopes,
                        "INVALID_SERVER_CONFIG")
                require(isinstance(item["grants"], dict) and item["grants"], "INVALID_SERVER_CONFIG")
                grant = {}
                for nid, repos in item["grants"].items():
                    require(nid in nodes and isinstance(repos, list) and bool(repos)
                            and all(isinstance(r, str) for r in repos)
                            and set(repos) <= set(nodes[nid]["repositories"]), "INVALID_SERVER_CONFIG")
                    grant[nid] = sorted(set(repos))
                grants[pid] = grant
                principals[pid] = Principal(pid, frozenset(r for rs in grant.values() for r in rs), scopes)
                hashes[pid] = digest
                envs.add(token_env)
                policy_principals[pid] = {"grants": grant, "scopes": sorted(scopes), "token_sha256": digest.hex()}
            require(bool(principals), "INVALID_SERVER_CONFIG")
            hosts, origins, limit = boundary(raw)
            local = raw.get("stdio_principal")
            require(local is None or local in principals, "INVALID_SERVER_CONFIG")
            lease = raw.get("lease_seconds", 60)
            require(type(lease) is int and 30 <= lease <= 300, "INVALID_SERVER_CONFIG")
            policy = {"nodes": node_policy, "principals": policy_principals}
            return cls(repositories=immutable({r: r for n in nodes.values() for r in n["repositories"]}),
                       principals=immutable(principals), token_hashes=immutable(hashes), token_envs=frozenset(envs),
                       allowed_hosts=hosts, allowed_origins=origins, max_body_bytes=limit, stdio_principal=local,
                       cluster_id=cluster_id, dsn=dsn, nodes=immutable(nodes), grants=immutable(grants), policy=immutable(policy),
                       policy_sha256=hashlib.sha256(canonical_json(policy)).hexdigest(), lease_seconds=lease)
        except (KeyError, TypeError, ValueError, OSError):
            raise TaskError("INVALID_SERVER_CONFIG") from None


@dataclass(frozen=True)
class NodeConfig(ServerConfig):
    cluster_id: str = ""
    node_id: str = ""
    dsn: str = field(default="", repr=False)
    capacity: int = 1

    @classmethod
    def load(cls, path):
        try:
            raw = strict_json(read_regular_file(path, limit=65536)[1])
            required = {"cluster_id", "node_id", "dsn_env", "token_env", "repositories", "capacity", "allowed_hosts"}
            require(required <= raw.keys() <= required | {"max_body_bytes", "allowed_origins"},
                    "INVALID_SERVER_CONFIG")
            cluster_id, node_id = name(raw["cluster_id"]), name(raw["node_id"])
            dsn, dsn_env = database(raw)
            token = secret(raw["token_env"])
            require(isinstance(raw["repositories"], dict) and raw["repositories"], "INVALID_SERVER_CONFIG")
            repos = {}
            for alias, root in raw["repositories"].items():
                require(isinstance(root, str) and Path(root).is_absolute(), "INVALID_SERVER_CONFIG")
                repos[name(alias)] = normalize_repository(root)
            require(len({r.root for r in repos.values()}) == len(repos), "INVALID_SERVER_CONFIG")
            capacity = raw["capacity"]
            require(type(capacity) is int and 1 <= capacity <= 1024, "INVALID_SERVER_CONFIG")
            hosts, origins, limit = boundary(raw)
            principal = Principal("controller", frozenset(repos), frozenset({"read", "control"}))
            return cls(repositories=immutable(repos), principals=immutable({"controller": principal}),
                       token_hashes=immutable({"controller": hashlib.sha256(token.encode()).digest()}),
                       token_envs=frozenset({dsn_env, raw["token_env"]}), allowed_hosts=hosts,
                       allowed_origins=origins, max_body_bytes=limit, cluster_id=cluster_id,
                       node_id=node_id, dsn=dsn, capacity=capacity)
        except (KeyError, TypeError, ValueError, OSError):
            raise TaskError("INVALID_SERVER_CONFIG") from None
