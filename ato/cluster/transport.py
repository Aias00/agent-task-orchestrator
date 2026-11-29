"""Bounded authenticated JSON RPC. No redirects, proxy inheritance or caller URLs."""
from __future__ import annotations

import ssl
import urllib.error
import urllib.request

from ato.cluster import PROTOCOL_VERSION
from ato.spec import TaskError, canonical_json, require, strict_json

MAX_RESPONSE = 8 * 1024 * 1024


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class NodeClient:
    def __init__(self, config):
        self.config = config

    def call(self, node_id, operation, arguments):
        require(node_id in self.config.nodes, "NOT_FOUND")
        node = self.config.nodes[node_id]
        body = canonical_json({"protocol": PROTOCOL_VERSION, "cluster_id": self.config.cluster_id,
                               "node_id": node_id, "operation": operation, "arguments": arguments})
        require(len(body) <= 1024 * 1024, "BODY_TOO_LARGE")
        try:
            context = ssl.create_default_context(cafile=node.get("ca_file"))
            opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect(),
                                                 urllib.request.HTTPSHandler(context=context))
            req = urllib.request.Request(node["url"] + "/node/v1/rpc", data=body, method="POST", headers={
                "Authorization": "Bearer " + node["token"], "Content-Type": "application/json"})
            try:
                response = opener.open(req, timeout=45)
            except urllib.error.HTTPError as exc:
                response = exc
            with response:
                require(response.status in {200, 400, 401, 403, 404, 409, 413, 500, 503}, "NODE_UNAVAILABLE")
                require(response.headers.get_content_type() == "application/json", "NODE_UNAVAILABLE")
                data = response.read(MAX_RESPONSE + 1)
                require(len(data) <= MAX_RESPONSE, "BODY_TOO_LARGE")
                result = strict_json(data)
                require(type(result.get("protocol")) is int and result.get("protocol") == PROTOCOL_VERSION and result.get("cluster_id") == self.config.cluster_id
                        and result.get("node_id") == node_id and type(result.get("ok")) is bool, "NODE_IDENTITY_MISMATCH")
                if not result["ok"]:
                    raise TaskError(result.get("error", {}).get("code", "NODE_UNAVAILABLE"))
                return result["data"]
        except TaskError:
            raise
        except Exception:
            raise TaskError("NODE_UNAVAILABLE") from None
