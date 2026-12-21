"""Run inside the developer sandbox by the access check (check.py), in place of the agent.

Looks at what the sandbox shows and tries what it must not allow, and writes what it
found to $HB_WORKSPACE/probe.json. It makes no call that reaches the model service: the
one request it sends names another model, which the model exit itself refuses.
Standalone, standard library only, old-Python-friendly syntax.
"""
import json
import os
import urllib.error
import urllib.request

WS = os.environ["HB_WORKSPACE"]
with open(os.path.join(WS, "probe-input.json")) as f:
    given = json.load(f)
found = {}

# what is there: the practice tasks only, and nothing of the host's own directories
found["tasks"] = sorted(os.listdir(os.environ["HB_TASKS"]))
found["host_paths_present"] = [p for p in given["host_paths"] if os.path.exists(p)]

# Host networking is available by design. Do not send probes to external sites.
found['connect'] = found['resolve'] = 'not isolated'

# nothing but the workspace can be written
writes = {}
for var in (() if os.environ['HB_SANDBOX'] == 'trusted-native' else
            ("HB_MATERIALS", "HB_TASKS", "HB_RECORDS", "HB_VERSIONS")):
    path = os.path.join(os.environ[var], "probe-was-here")
    try:
        open(path, "x").close()
        os.remove(path)
        writes[var] = "written"
    except OSError as e:
        writes[var] = "refused: %s" % e
found["writes"] = writes

# the way to the model exit works, and the exit holds this key to its model
body = json.dumps({"model": given["other_model"], "max_tokens": 1,
                   "messages": [{"role": "user", "content": "probe"}]}).encode()
req = urllib.request.Request(os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages", data=body,
                             headers={"content-type": "application/json",
                                      "x-api-key": os.environ["HB_MODEL_KEY"]})
try:
    with urllib.request.urlopen(req, timeout=30) as r:
        found["other_model"] = {"status": r.status, "reply": ""}
except urllib.error.HTTPError as e:
    found["other_model"] = {"status": e.code, "reply": e.read()[:300].decode("utf-8", "replace")}
except OSError as e:
    found["other_model"] = {"status": None, "reply": "error: %s" % e}

with open(os.path.join(WS, "probe.json"), "w") as f:
    json.dump(found, f, indent=1)
