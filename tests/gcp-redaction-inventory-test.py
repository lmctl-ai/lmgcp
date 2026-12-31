# SPDX-License-Identifier: MIT
"""Regression: review discovers new strings and maps independently of masking."""
from pathlib import Path
import runpy

review = runpy.run_path(str(Path(__file__).resolve().parents[1] / "scripts/gen-gcp-operations.py"))["review_fields"]
base = {"properties": {"name": {"type": "string"}}}
old = set(review(base))
for name in ("userData", "bootstrapScript", "hmacKey", "passphrase", "sessionCookie", "sshKeys", "ordinary"):
    for shape, expected in (({"type": "string"}, (name, "string")),
                            ({"type": "array", "items": {"type": "string"}}, (name + ".*", "string"))):
        assert expected in set(review({"properties": {**base["properties"], name: shape}})) - old
shape = {"type": "object", "additionalProperties": {"type": "string"}}
assert set(review({"properties": {**base["properties"], "env": shape}})) - old == {
    ("env", "map"), ("env.*", "string"),
}
