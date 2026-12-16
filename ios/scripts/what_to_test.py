#!/usr/bin/env python3
"""Sets a TestFlight build's "What to Test" (en-US) from a text file.

Usage: what_to_test.py <build number> <notes file>

Reads the App Store Connect API key from ASC_KEY_PATH, ASC_KEY_ID and
ASC_ISSUER_ID. A build shows up in the API a while after its upload, so
this waits for it (up to WAIT_MINUTES, default 60). Needs PyJWT with
cryptography (pip install "pyjwt[crypto]").
"""

from __future__ import annotations

import json
import os
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

import jwt

API = os.environ.get("ASC_API_URL", "https://api.appstoreconnect.apple.com/v1")  # set only by tests
BUNDLE_ID = "social.courier.app"
LOCALE = "en-US"
MAX_LENGTH = 4000  # TestFlight's limit for "What to Test"


def token() -> str:
    with open(os.environ["ASC_KEY_PATH"]) as f:
        key = f.read()
    now = int(time.time())
    return jwt.encode(
        {"iss": os.environ["ASC_ISSUER_ID"], "iat": now, "exp": now + 15 * 60, "aud": "appstoreconnect-v1"},
        key,
        algorithm="ES256",
        headers={"kid": os.environ["ASC_KEY_ID"], "typ": "JWT"},
    )


def call(method: str, path: str, body: dict | None = None) -> dict:
    req = urllib.request.Request(
        API + path,
        method=method,
        data=json.dumps(body).encode() if body is not None else None,
        headers={"Authorization": "Bearer " + token(), "Content-Type": "application/json"},
    )
    with urllib.request.urlopen(req, timeout=30) as resp:
        raw = resp.read()
    return json.loads(raw) if raw else {}


def find_build(app_id: str, build: str) -> str | None:
    q = urllib.parse.urlencode({"filter[app]": app_id, "filter[version]": build, "limit": 1})
    data = call("GET", "/builds?" + q)["data"]
    return data[0]["id"] if data else None


def set_notes(build_id: str, notes: str) -> None:
    existing = call("GET", f"/builds/{build_id}/betaBuildLocalizations")["data"]
    mine = [l for l in existing if l["attributes"].get("locale") == LOCALE]
    if mine:
        call("PATCH", f"/betaBuildLocalizations/{mine[0]['id']}", {"data": {
            "type": "betaBuildLocalizations", "id": mine[0]["id"], "attributes": {"whatsNew": notes},
        }})
    else:
        call("POST", "/betaBuildLocalizations", {"data": {
            "type": "betaBuildLocalizations",
            "attributes": {"locale": LOCALE, "whatsNew": notes},
            "relationships": {"build": {"data": {"type": "builds", "id": build_id}}},
        }})


def main() -> int:
    build, path = sys.argv[1], sys.argv[2]
    with open(path, encoding="utf-8") as f:
        notes = f.read().strip()
    if len(notes) > MAX_LENGTH:
        print(f"::error::{path} is {len(notes)} characters; TestFlight allows {MAX_LENGTH}.")
        return 1

    apps = call("GET", "/apps?" + urllib.parse.urlencode({"filter[bundleId]": BUNDLE_ID}))["data"]
    if not apps:
        print(f"::error::No app with bundle ID {BUNDLE_ID}")
        return 1
    app_id = apps[0]["id"]

    deadline = time.time() + int(os.environ.get("WAIT_MINUTES", "60")) * 60
    while True:
        try:
            build_id = find_build(app_id, build)
            if build_id:
                set_notes(build_id, notes)
                print(f"Set What to Test on build {build}.")
                return 0
            print(f"Build {build} isn't in App Store Connect yet; waiting.")
        except urllib.error.HTTPError as e:
            # Apple can refuse while the build is still processing: try again.
            print(f"App Store Connect said {e.code}: {e.read()[:300]!r}; trying again.")
        if time.time() > deadline:
            print(f"::warning::Gave up waiting for build {build}: add What to Test in App Store Connect.")
            return 1
        time.sleep(int(os.environ.get("POLL_SECONDS", "60")))


if __name__ == "__main__":
    sys.exit(main())
