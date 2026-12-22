#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

python3 - <<'PY'
import json
import os
import pathlib
import re
import sys

import yaml
from jsonschema import Draft202012Validator

root = pathlib.Path(".")

# 1. Validate all JSON Schemas (spec/*.schema.json and schemas/*.schema.json) as Draft 2020-12.
schema_files = sorted(list((root / "spec").glob("*.schema.json")) + list((root / "schemas").glob("*.schema.json")))
if not schema_files:
    sys.exit("FAIL: no JSON Schema files found under spec/ or schemas/")
for sf in schema_files:
    doc = json.loads(sf.read_text(encoding="utf-8"))
    Draft202012Validator.check_schema(doc)
    print(f"OK: {sf} is a valid Draft 2020-12 JSON Schema")

# 2. Validate spec/openapi.yaml (OpenAPI 3.1.x + required routes).
openapi_path = root / "spec/openapi.yaml"
openapi = yaml.safe_load(openapi_path.read_text(encoding="utf-8"))
if not isinstance(openapi, dict):
    sys.exit("FAIL: spec/openapi.yaml did not parse into a mapping")
version = str(openapi.get("openapi", ""))
if not version.startswith("3.1."):
    sys.exit(f"FAIL: spec/openapi.yaml expected OpenAPI 3.1.x, got {version!r}")
paths = openapi.get("paths", {})
required_paths = [
    "/_cp/healthz",
    "/_cp/hooks/github",
    "/_cp/hooks/gitlab",
    "/_cp/hooks/signals/{adapter}",
    "/_cp/api/forge/events",
    "/_cp/api/delivery/runs",
    "/_cp/api/delivery/runs/{id}/approve",
    "/_cp/api/signals",
    "/_cp/api/context/providers",
    "/gw/{provider}/{path}",
]
missing = [p for p in required_paths if p not in paths]
if missing:
    sys.exit(f"FAIL: spec/openapi.yaml missing required paths: {missing}")
print(f"OK: spec/openapi.yaml parsed cleanly (OpenAPI {version}, {len(paths)} paths)")

# 3. Validate entity/control-plane.entity.json (Entity v3).
entity_path = root / "entity/control-plane.entity.json"
entity_doc = json.loads(entity_path.read_text(encoding="utf-8"))
if entity_doc.get("$schema") != "urn:smarty-cab:entity:3":
    sys.exit(f"FAIL: entity/control-plane.entity.json unexpected $schema: {entity_doc.get('$schema')!r}")
cols = entity_doc.get("collections", [])
if len(cols) != 20:
    sys.exit(f"FAIL: entity/control-plane.entity.json expected 20 collections, found {len(cols)}")
print(f"OK: {entity_path} valid Entity v3 ({len(cols)} collections)")

# 4. Enforce zero Cyrillic outside explicit UI localization directories.
cyr = re.compile(r"[\u0400-\u04FF]")
locale_prefixes = ("locales/", "resources/lang/", "i18n/")
cyr_hits = []
for dirpath, dirnames, filenames in os.walk("."):
    dirnames[:] = [d for d in dirnames if d not in (".git", "dist", "build")]
    for fn in filenames:
        rel = os.path.relpath(os.path.join(dirpath, fn), ".").replace(os.sep, "/")
        if rel.startswith(locale_prefixes):
            continue
        try:
            text = pathlib.Path(rel).read_text(encoding="utf-8")
        except Exception:
            continue
        if cyr.search(text):
            cyr_hits.append(rel)
if cyr_hits:
    sys.exit(f"FAIL: Cyrillic found outside UI locale files: {cyr_hits}")
print("OK: 0 Cyrillic characters outside UI localization files")

# 5. Enforce zero PocketBase references in Go module and source files.
pb_hits = []
for rel in ["go.mod", "go.sum"] + [str(p) for p in sorted(root.rglob("*.go"))]:
    p = pathlib.Path(rel)
    if p.exists() and "pocketbase" in p.read_text(encoding="utf-8").lower():
        pb_hits.append(rel)
if pb_hits:
    sys.exit(f"FAIL: forbidden PocketBase references found in: {pb_hits}")
print("OK: 0 PocketBase references in go.mod, go.sum, and *.go")
PY

# 6. Verify Entity v3 store and Laravel Go bootstrap contract tests.
go test -count=1 ./internal/store/... ./bootstrap/...
echo "OK: Entity v3 store and Laravel Go bootstrap tests passed"
