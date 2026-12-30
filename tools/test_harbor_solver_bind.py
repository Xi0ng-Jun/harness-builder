import os
import io
import tarfile
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import harbor_solver_bind as bind


PASSWD = "root:x:0:0:root:/root:/bin/sh\nagent:x:1001:1001::/home/agent:/bin/sh\n"
GROUP = "root:x:0:\nagent:x:1001:\n"


class SolverBindTest(unittest.TestCase):
    def test_entrypoint_repair_requires_exact_regular_file(self):
        raw = (bind.SOURCE / "environment-env-single/environment/entrypoint.sh").read_bytes()
        for mode, data, kind, expected in [(0o711, raw, tarfile.REGTYPE, True),
                                           (0o755, raw, tarfile.REGTYPE, False),
                                           (0o700, raw + b"x", tarfile.REGTYPE, None),
                                           (0o711, raw, tarfile.SYMTYPE, None)]:
            buf = io.BytesIO()
            with tarfile.open(fileobj=buf, mode="w") as tar:
                item = tarfile.TarInfo("harbor-env-test-entrypoint")
                item.mode, item.type, item.size = mode, kind, len(data)
                tar.addfile(item, io.BytesIO(data))
            with self.subTest(mode=mode, kind=kind):
                if expected is None:
                    with self.assertRaises(ValueError):
                        bind.check_entrypoint(buf.getvalue())
                else:
                    self.assertEqual(bind.check_entrypoint(buf.getvalue()), expected)

    def test_only_numeric_agent_fields_change(self):
        self.assertEqual(bind.align_accounts(PASSWD, GROUP, 1005, 1006),
                         (PASSWD.replace("1001:1001", "1005:1006"), GROUP.replace("1001", "1006")))

    def test_reject_ambiguous_or_root_accounts(self):
        for pw, gr, uid, gid in ((PASSWD, GROUP, 0, 1), (PASSWD, GROUP, 1, 0),
                                 (PASSWD + "other:x:1005:7::/:/bin/sh\n", GROUP, 1005, 1006),
                                 (PASSWD, GROUP + "other:x:1006:\n", 1005, 1006),
                                 (PASSWD, GROUP.replace("agent", "notagent"), 1005, 1006)):
            with self.assertRaises(ValueError):
                bind.align_accounts(pw, gr, uid, gid)

    def test_no_start_no_retag_and_always_remove_staging_container(self):
        cid, image = "a" * 64, "sha256:" + "b" * 64
        for uid, diff, expected in ((1001, "", "base"), (1005, "C /etc\nC /etc/passwd", image),
                                    (1005, "C /etc\nC /app/solution.py", None)):
            calls = []

            def docker(*args):
                calls.append(args)
                if args[0] == "create":
                    return cid
                if args[0] == "cp" and args[1].startswith(cid + ":"):
                    Path(args[2]).write_text(PASSWD if args[1].endswith("passwd") else GROUP)
                if args[0] == "diff":
                    return diff
                if args[0] in ("commit", "image"):
                    self.assertTrue(args[-1].startswith("local/hb-accept-agent-"))
                    return image

            with tempfile.TemporaryDirectory() as tmp, patch.object(bind, "docker", docker), \
                    patch.object(os, "getuid", return_value=uid), patch.object(os, "getgid", return_value=1001):
                if expected is None:
                    with self.assertRaises(ValueError):
                        bind.agent_image("base", Path(tmp))
                else:
                    self.assertEqual(bind.agent_image("base", Path(tmp)), expected)
            self.assertEqual(calls[-1], ("rm", "-f", cid))
            self.assertNotIn("start", [c[0] for c in calls])
            self.assertEqual(sum(c[0] == "commit" for c in calls), int(expected == image))
