#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Project the pinned Google discovery documents into the embedded JSON catalog."""
import argparse
import gzip
import json
from pathlib import Path
import re
import subprocess

ROOT = Path(__file__).resolve().parents[1]
SERVICES = dict(compute="v1", serviceusage="v1", cloudresourcemanager="v3", iam="v1",
                cloudbilling="v1", billingbudgets="v1", monitoring="v3", logging="v2")
# Refuse credential issuance, not inventory actions whose response schema can carry sensitive fields.
SECRET_OPERATIONS = {
    "iam.projects.serviceAccounts.keys.create", "iam.projects.serviceAccounts.signBlob",
    "iam.projects.serviceAccounts.signJwt", "iam.projects.locations.oauthClients.credentials.create",
    "iam.locations.workforcePools.providers.scimTenants.tokens.create",
    "monitoring.projects.notificationChannels.getVerificationCode",
}
WITHHOLD = {
    "SerialPortOutput": {"contents"}, "Screenshot": {"contents"}, "GuestAttributes": {"variableValue"},
    "GuestAttributesEntry": {"value"}, "InterconnectMacsecConfigPreSharedKey": {"cak", "ckn"},
}
SECRET_FIELD = re.compile(
    r"(?:^|\b)(?:secret|password|passwd|privatekey|privatekeydata|passworddata|apikey|authkey|servicekey|"
    r"routingkey|accesskey|accesstoken|refreshtoken|authtoken|idtoken|oauthtoken|securitytoken|"
    r"initialaccesstoken|bearertoken|clientsecret|oauth2clientsecret|sharedsecret|secretvalue|"
    r"verificationcode|signedjwt|signedblob|token|cak|ckn)$"
)
# Match descriptions that identify the value itself as a credential, not references to
# keys, hashes, page cursors, labels describing policy, or arbitrary mentions in prose.
SECRET_DESCRIPTION = re.compile(
    r"^(?:(?:\[?output only\]?|optional|required|input only)[.:]?\s*)*(?:(?:the|a|an)\s+)?"
    r"(?:(?:oauth(?:2)?\s+)?(?:client secret|access token|refresh token|id token)|"
    r"(?:api|private|pre[- ]shared) key(?: data)?|(?:bearer|authentication|security) token|password|shared secret)"
    r"(?=\s*(?:[.,;:]|$)|\s+(?:for|of|used|to|that|which|associated|as|encoded|in)\b)", re.I,
)


def redaction_graph(schemas):
    def node(schema, owner="", path=()):
        if "$ref" in schema:
            return {"ref": schema["$ref"]}
        out = {}
        for field, prop in schema.get("properties", {}).items():
            normalized = re.sub(r"[_-]", "", field.lower())
            metadata_value = owner == "Metadata" and (*path, field) == ("items", "*", "value")
            if field not in {"pageToken", "nextPageToken"} and (
                metadata_value or field in WITHHOLD.get(owner, ()) or SECRET_FIELD.fullmatch(normalized)
                or (prop.get("type") == "string" and SECRET_DESCRIPTION.search(prop.get("description", "")))
            ):
                child = {"withhold": True}
            elif (owner, field) in {("HttpCheck", "headers"), ("NotificationChannel", "labels")}:
                child = {"each": {"withhold": True}}
            else:
                child = node(prop, owner, (*path, field))
            if child:
                out.setdefault("fields", {})[field] = child
        for key in ("items", "additionalProperties"):
            if isinstance(schema.get(key), dict):
                child = node(schema[key], owner, (*path, "*"))
                if child:
                    out["each"] = child
        return out

    graph = {name: node(schema, name) for name, schema in schemas.items()}

    def prune(rule, active):
        if rule.get("withhold") or rule.get("ref") in active:
            return rule
        fields = {k: child for k, v in rule.get("fields", {}).items() if (child := prune(v, active))}
        each = prune(rule.get("each", {}), active) if "each" in rule else {}
        return {**({"fields": fields} if fields else {}), **({"each": each} if each else {})}

    active = set()
    while True:
        found = {name for name, rule in graph.items() if prune(rule, active)}
        if found == active:
            return {name: prune(graph[name], active) for name in active}
        active = found


def project(service, doc):
    schemas = doc["schemas"]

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
            spec["parameters"] = {n: {k: p[k] for k in ("location", "type", "required", "repeated", "enum", "pattern") if k in p}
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
        if m["id"] in SECRET_OPERATIONS:
            spec["credential_response"] = True
        if m.get("supportsMediaUpload") or m.get("supportsMediaDownload") or m.get("useMediaDownloadService"):
            spec["media"] = True
        out[name] = spec
    assert out, service
    return {"origin": doc["rootUrl"].rstrip("/"), "version": doc["version"],
            "revision": doc["revision"], "operations": out, "redactions": redaction_graph(schemas)}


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
