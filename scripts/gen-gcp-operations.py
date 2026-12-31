#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Project the pinned Google discovery documents into the embedded JSON catalog."""
import argparse
import gzip
import json
from pathlib import Path
import subprocess

ROOT = Path(__file__).resolve().parents[1]
SERVICES = dict(compute="v1", serviceusage="v1", cloudresourcemanager="v3", iam="v1",
                cloudbilling="v1", billingbudgets="v1", monitoring="v3", logging="v2")
# These are response fields, not request parameters. Disallow the whole operation even in dry mode.
SECRET_FIELDS = set("accessToken refreshToken idToken oauthToken token signedJwt signedBlob clientSecret "
                    "privateKeyData privateKey secretValue password passwordData verificationCode initialAccessToken "
                    "securityToken signature oauth2ClientSecret sharedSecret".split())
SECRET_OPERATIONS = {"monitoring.projects.notificationChannels.getVerificationCode"}


def project(service, doc):
    schemas = doc["schemas"]

    def sensitive(schema, seen):
        ref = schema.get("$ref")
        if ref:
            return ref not in seen and sensitive(schemas[ref], seen | {ref})
        props = schema.get("properties", {})
        return bool(SECRET_FIELDS.intersection(props)) or any(sensitive(p, seen) for p in props.values()) or any(
            sensitive(schema[k], seen) for k in ("items", "additionalProperties") if isinstance(schema.get(k), dict))

    def operations(resource):
        for method in resource.get("methods", {}).values():
            yield method
        for child in resource.get("resources", {}).values():
            yield from operations(child)

    out = {}
    for m in operations(doc):
        name = m["id"].removeprefix(service + ".")
        assert name != m["id"] and name not in out, m["id"]
        spec = {"method": m["httpMethod"], "path": doc.get("servicePath", "") + m["path"]}
        params = m.get("parameters", {})
        if params:
            spec["parameters"] = {n: {k: p[k] for k in ("location", "type", "required", "repeated", "enum") if k in p}
                                  for n, p in params.items()}
        body = m.get("request", {}).get("$ref")
        if body:
            spec["body"] = body
        response = m.get("response", {}).get("$ref")
        if response:
            spec["response"] = response
            props = schemas[response].get("properties", {})
            if "nextPageToken" in props:
                if "pageToken" in params:
                    spec["pagination"] = "query"
                elif body and "pageToken" in schemas[body].get("properties", {}):
                    spec["pagination"] = "body"
                spec["collections"] = [n for n, p in props.items() if p.get("type") == "array" or "additionalProperties" in p]
            if response == "Operation":
                spec["long_running"] = True
            if m["id"] in SECRET_OPERATIONS or sensitive(schemas[response], {response}):
                spec["credential_response"] = True
        if m.get("supportsMediaUpload") or m.get("supportsMediaDownload") or m.get("useMediaDownloadService"):
            spec["media"] = True
        out[name] = spec
    assert out, service
    return {"origin": doc["rootUrl"].rstrip("/"), "version": doc["version"],
            "revision": doc["revision"], "operations": out}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    pin = json.loads(subprocess.check_output(["go", "list", "-m", "-json", "google.golang.org/api"], cwd=ROOT))
    module = Path(pin["Dir"])
    services = {s: project(s, json.loads((module / s / v / (s + "-api.json")).read_bytes())) for s, v in SERVICES.items()}
    raw = json.dumps({"sdk": pin["Version"], "services": services}, sort_keys=True, separators=(",", ":")).encode()
    generated = gzip.compress(raw, compresslevel=9, mtime=0)
    # Python 3.11/3.12 delegates mtime=0 to zlib and can emit a platform-specific OS byte.
    generated = generated[:9] + b"\xff" + generated[10:]
    target = ROOT / "internal/operations/catalog.json.gz"
    if args.check:
        if not target.exists() or gzip.decompress(target.read_bytes()) != raw:
            raise SystemExit("GCP discovery catalog is stale; run python3 scripts/gen-gcp-operations.py")
    else:
        target.write_bytes(generated)


if __name__ == "__main__":
    main()
