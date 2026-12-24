// Package products runs the external coding products claude-code, codex and
// dsh as solver and developer agents directly on the host, replacing the
// Python launchers (products/*/launch.py and developer.py) that used to run
// inside a container.
//
// Each product has an embedded descriptor (adapters/NAME/product.json) and an
// initial harness (adapters/NAME/harness: start and MANIFEST.md). Launchers
// are computed as an exec [Plan] by pure functions ([Launch], [Develop]) and
// carried out by [Exec], which prepares the files the plan names and replaces
// the current process with the product's program.
//
// # Solver contract (hb-host _launch PRODUCT [ARGS...])
//
// The harness's start script runs `"$HB_HOST" _launch PRODUCT` with the task
// on stdin. The container mounts of the Python launchers are replaced by
// environment variables naming host paths:
//
//	HB_PRODUCT_RUNTIME   absolute path of the installed product runtime
//	                     (was /opt/hb/product); the program is bin/claude,
//	                     bin/codex, bin/dsh or bin/dsh-from-snapshot in it
//	HB_PRODUCT_SETTINGS  absolute path of the fixed settings JSON file
//	                     {"model": "...", "settings": {...}, ...}
//	                     (was /opt/hb/fixed.json); other keys are ignored
//	HB_LOGS              the run's log folder; product homes go under it
//	                     (the container default /logs/agent/hb is gone)
//	HB_HARNESS           the harness folder (codex, dsh)
//	HB_MODEL_URL         gateway base URL
//	HB_MODEL_KEY         gateway key (claude-code, codex); passed to the
//	                     product through the environment, never in argv
//	HB_HOST              absolute path of hb-host, used by start scripts
//
// The Python launchers read fixed.json from a read-only mount that start
// could not change. On the host there is no such boundary: start controls the
// environment of its children, so HB_PRODUCT_SETTINGS only keeps honest
// harnesses on the researcher's settings. The gateway's request checks
// ([Issue]) remain the enforcement point.
//
// # Developer contract (hb-host _develop-product PRODUCT [ARGS...])
//
//	HB_DEVELOPER_RUNTIME absolute path of the installed product runtime
//	HB_BRIEF             file placed on the product's stdin
//	HB_MODEL, HB_MODEL_URL, HB_MODEL_KEY
//	HOME                 product home parent (codex falls back to HB_WORKSPACE)
//	HB_RESEARCHER        researcher folder: claude-code reads .claude/, skills/,
//	                     CLAUDE.md and settings.json; codex reads codex-home/;
//	                     dsh reads plugins/ and product/
//	HB_DSH_STOCK         dsh only: stock source used when HB_RESEARCHER has no product/
package products
