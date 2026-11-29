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
                require(response.headers.get_content_type() == "application/json", "NODE_PROTOCOL_ERROR")
                data = response.read(MAX_RESPONSE + 1)
                require(len(data) <= MAX_RESPONSE, "BODY_TOO_LARGE")
                result = strict_json(data, "NODE_PROTOCOL_ERROR")
                # The HTTP authentication middleware can reject before creating a node RPC envelope.
                error = result.get("error")
                if response.status == 401 and isinstance(error, dict) and error.get("code") == "AUTH_REQUIRED":
                    raise TaskError("NODE_AUTH_REQUIRED")
                require(type(result.get("protocol")) is int and result.get("protocol") == PROTOCOL_VERSION
                        and type(result.get("ok")) is bool, "NODE_PROTOCOL_ERROR")
                require(result.get("cluster_id") == self.config.cluster_id
                        and result.get("node_id") == node_id, "NODE_IDENTITY_MISMATCH")
                if not result["ok"]:
                    require(isinstance(error, dict) and isinstance(error.get("code"), str), "NODE_PROTOCOL_ERROR")
                    raise TaskError(error["code"])
                require(isinstance(result.get("data"), dict), "NODE_PROTOCOL_ERROR")
                return result["data"]
        except TaskError:
            raise
        except (TimeoutError, urllib.error.URLError) as exc:
            timeout = isinstance(exc, TimeoutError) or isinstance(getattr(exc, "reason", None), TimeoutError)
            raise TaskError("NODE_TIMEOUT" if timeout else "NODE_UNAVAILABLE") from None
        except Exception:
            raise TaskError("NODE_UNAVAILABLE") from None
