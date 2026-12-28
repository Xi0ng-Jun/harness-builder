# Repair `kv-store-cli`

Preserve executable permission on `./bin/kvctl`, return exit code `1` when `get` misses a key, support `=` inside values (`key=val=with=eq`), and implement append-only deletion tombstones.
