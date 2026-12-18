#!/usr/bin/env python3
"""A stand-in for a real model: an OpenAI-compatible upstream that always gives
the same plan explanation. It lets the plan-review action be shown and tested
through a real gateway with no account, no key and no cost.

Usage: stub-upstream.py PORT
"""

import http.server
import json
import sys

ANSWER = """\
The orders database is the one to stop on. Changing its identifier means it is destroyed and \
created again, so its data is gone unless there is a snapshot to restore, and the new one is \
reachable from the internet [F1] [F6].

- Access gets much wider at once: the deploy role no longer checks which repository is asking, \
and it gains `AdministratorAccess` [F3] [F4]. Together they let any repository on GitHub run the account.
- SSH opens to everyone [F7], and the assets bucket loses its public access block [F2] [F8].
- Ask who the ops group is before giving it `cluster-admin` [F5], and whether the web service is meant to be public [F9].
- Find out which address the partner rule will allow [F10], and read the chart's diff [F12].
"""


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.reply("application/json", json.dumps({"data": [{"id": "stub-model"}]}))

    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        chunks = [
            {"choices": [{"delta": {"content": ANSWER}, "finish_reason": None}]},
            {"choices": [{"delta": {}, "finish_reason": "stop"}]},
            {"choices": [], "usage": {"prompt_tokens": 1500, "completion_tokens": 230}},
        ]
        events = [json.dumps(c) for c in chunks] + ["[DONE]"]
        self.reply("text/event-stream", "".join(f"data: {e}\n\n" for e in events))

    def reply(self, kind, body):
        data = body.encode()
        self.send_response(200)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass


http.server.ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
