"""Loopback-only Responses fault fixture for the native Codex smoke test."""

import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import re
from threading import Thread


class SampleProtocolFixture:
    def __init__(self, port, upstream_port):
        self.upstream_port = upstream_port
        self.hold_usage = False
        self.activate(None)
        fixture = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def reply(self, status, content_type, body, request_id=None):
                self.send_response(status)
                self.send_header("Content-Type", content_type)
                self.send_header("Content-Length", str(len(body)))
                if request_id:
                    self.send_header("X-YUE-Request-ID", request_id)
                self.end_headers()
                self.wfile.write(body)

            def do_GET(self):
                if self.path=="/gateway/v1/health":
                    return self.reply(*fixture.forward("GET", self.path, b"", {}))
                if not re.fullmatch(r"/gateway/v1/sample-runs/[0-9a-f-]{36}/usage", self.path):
                    return self.send_error(404)
                headers = {"Authorization": self.headers["Authorization"]} if "Authorization" in self.headers else {}
                status, content_type, payload, request_id = fixture.forward("GET", self.path, b"", headers)
                if fixture.hold_usage and status == 200:
                    report = json.loads(payload)
                    report.update(settled_count=0, charge_micro_cny="0")
                    payload = json.dumps(report).encode()
                self.reply(status, content_type, payload, request_id)

            def do_POST(self):
                if self.path != "/gateway/v1/responses":
                    return self.send_error(404)
                length = int(self.headers.get("Content-Length", "0"))
                if not 0 < length <= 1 << 20:
                    return self.send_error(400)
                headers = {key: self.headers[key] for key in ("Authorization", "Content-Type", "Accept",
                           "X-YUE-Sample-Run", "X-YUE-Sample-Skill-Version") if key in self.headers}
                self.reply(*fixture.responses(self.rfile.read(length), headers))

        self.server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
        self.thread = Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def close(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)

    def activate(self, fault):
        self.fault = fault
        self.original_id = None
        self.sent_id = None
        self.fired = False
        self.request_id = None

    def forward(self, method, path, body, headers):
        connection = http.client.HTTPConnection("127.0.0.1", self.upstream_port, timeout=15)
        try:
            connection.request(method, path, body=body, headers=headers)
            response = connection.getresponse()
            return (response.status, response.getheader("Content-Type", "application/json"),
                    response.read(), response.getheader("X-YUE-Request-ID"))
        except OSError:
            return 503, "application/json", b'{"status":"unavailable"}', None
        finally:
            connection.close()

    @staticmethod
    def error(code):
        message = "Synthetic continuation fault"
        if code == "UPSTREAM_PROTOCOL_ERROR":
            message = f"{code}: Incorrect tool output call ID in the isolated fixture"
        body = json.dumps({"error": {"type": code, "code": code, "message": message}})
        return 502, "application/json", body.encode(), None

    def responses(self, body, headers):
        fault = self.fault
        if fault in {"wrong_call_id", "continuation"}:
            inputs = json.loads(body)["input"]
            outputs = [item for item in inputs if item.get("type") == "function_call_output"]
            if outputs:
                seen = outputs[-1]["call_id"]
                self.fired = seen == self.sent_id
                if fault == "wrong_call_id":
                    self.fired = self.fired and seen != self.original_id
                    return self.error("UPSTREAM_PROTOCOL_ERROR")
                return self.error("UPSTREAM_UNKNOWN")
        if fault == "text_only":
            body = body.replace(b"YUE_SAMPLE_TOOL", b"YUE_SAMPLE_TEXT_ONLY")
        status, kind, payload, request_id = self.forward("POST", "/gateway/v1/responses", body, headers)
        if status != 200 or not fault:
            return status, kind, payload, request_id
        self.request_id = request_id
        frames = payload.split(b"\n\n")
        if fault == "text_only":
            self.fired = b"event: response.completed" in payload and b'"type":"function_call"' not in payload
        elif fault == "missing_terminal":
            kept = [frame for frame in frames if not frame.startswith(b"event: response.completed\n")]
            self.fired = len(kept) < len(frames)
            payload = b"\n\n".join(kept)
        elif fault in {"wrong_call_id", "continuation"}:
            for frame in frames:
                if not frame.startswith(b"event: response.output_item.done\n"):
                    continue
                item = json.loads(frame.split(b"data: ", 1)[1])["item"]
                if item["type"] == "function_call":
                    self.original_id = item["call_id"]
                    self.sent_id = self.original_id + "_wrong" if fault == "wrong_call_id" else self.original_id
                    before = json.dumps(self.original_id).encode()
                    after = json.dumps(self.sent_id).encode()
                    payload = payload.replace(b'"call_id":' + before, b'"call_id":' + after)
        return status, kind, payload, request_id
