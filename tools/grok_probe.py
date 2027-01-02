#!/usr/bin/env python3
"""Find out which models cli-chat-proxy.grok.com serves to DroidProxy's Grok sign-in.

    python3 grok_probe.py                      # list models, then try Grok 5 candidates
    python3 grok_probe.py --list-only          # no inference requests
    python3 grok_probe.py --model some-id      # try only this id (repeatable)
    python3 grok_probe.py --client-version 2.1.0 --header 'x-foo: bar'

The script reads the access token DroidProxy saved in ~/.cli-proxy-api and sends
it only to cli-chat-proxy.grok.com. It never prints the token, never writes a
credential file and never refreshes the token itself, because refresh tokens
rotate. When the token is stale it asks the running DroidProxy to refresh it.
The output includes account email and team ids, so review it before sharing.
"""

import argparse
import base64
import http.client
import io
import json
import os
import platform
import re
import shutil
import ssl
import subprocess
import sys
import time
import uuid
from pathlib import Path

PROXY_HOST = "cli-chat-proxy.grok.com"
DROIDPROXY_VERSION = "1.0.40"
LEGACY_CLI_VERSION = "1.0.122"
UNIFIED_CLI_VERSION = "2.0.31"
CONTROL_MODEL = "grok-4.7"
DEFAULT_CANDIDATES = ["grok-5-beta", "grok-5-beta-576k"]
# Listed models that need no probing. Anything else listed is tried, in case
# Grok 5 is served under an unrelated name.
KNOWN_MODEL = re.compile(r"^grok-(4(\.|-|$)|imagine)")
MAX_DISCOVERED = 5
REFRESH_MARGIN_S = 120
TIMEOUT_S = 60
MAX_BODY = 4 << 20

SECRETS = set()


def say(text=""):
    for secret in SECRETS:
        text = text.replace(secret, "<redacted>")
    # Keep terminal control characters from upstream text off the screen.
    print(re.sub(r"[\x00-\x08\x0b-\x1f\x7f]", "?", text), flush=True)


def one_line(text, limit=300):
    text = " ".join(str(text).split())
    return text if len(text) <= limit else text[:limit] + "..."


def read_json(path):
    try:
        return json.loads(Path(path).read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None


def parse_json(raw):
    try:
        return json.loads(raw.decode("utf-8", "replace"))
    except ValueError:
        return None


def jwt_claims(token):
    parts = token.split(".") if isinstance(token, str) else []
    if len(parts) != 3:
        return {}
    try:
        claims = json.loads(base64.urlsafe_b64decode(parts[1] + "=" * (-len(parts[1]) % 4)))
    except ValueError:
        return {}
    return claims if isinstance(claims, dict) else {}


def fields(obj, names):
    return " ".join(f"{n}={obj[n]}" for n in names if obj.get(n) not in (None, "", []))


# Credentials


def load_credentials(auth_dir, chosen=None):
    """Return (path, data) for the file DroidProxy would use: newest enabled."""
    found = []
    paths = [Path(chosen).expanduser()] if chosen else sorted(Path(auth_dir).glob("*.json"))
    for path in paths:
        data = read_json(path)
        if not isinstance(data, dict) or str(data.get("type", "")).lower() != "grok-cli":
            continue
        if not data.get("access") or not data.get("refresh"):
            continue
        if data.get("disabled") and not chosen:
            continue
        found.append((path.stat().st_mtime, str(path), data))
    if not found:
        return None, None, 0
    found.sort(key=lambda item: item[0])
    _, path, data = found[-1]
    SECRETS.update((data["access"], data["refresh"]))
    return Path(path), data, len(found)


def seconds_left(data):
    try:
        return float(data.get("expires") or 0) / 1000 - time.time()
    except (TypeError, ValueError):
        return 0


def ask_droidproxy_to_refresh(port):
    """Any Grok request through DroidProxy makes it refresh a stale token."""
    body = json.dumps(request_body(CONTROL_MODEL))
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=TIMEOUT_S)
    try:
        conn.request("POST", "/v1/responses", body, {"Content-Type": "application/json"})
        conn.getresponse().read(MAX_BODY)
    except (OSError, http.client.HTTPException) as err:
        say(f"Could not reach DroidProxy on port {port}: {err}")
    finally:
        conn.close()


# HTTP


def tls_context():
    ctx = ssl.create_default_context()
    if not ctx.get_ca_certs() and os.path.exists("/etc/ssl/cert.pem"):
        ctx.load_verify_locations("/etc/ssl/cert.pem")
    return ctx


class Client:
    def __init__(self, token):
        self.token = token
        self.ctx = tls_context()

    def connect(self):
        return http.client.HTTPSConnection(PROXY_HOST, 443, timeout=TIMEOUT_S, context=self.ctx)

    def request(self, method, path, headers, body=None, reader=None):
        """Return (status, result). Status 0 is a network failure. Redirects are not followed."""
        all_headers = {"authorization": f"Bearer {self.token}", "accept": "*/*"}
        all_headers.update(headers)
        payload = None
        if body is not None:
            payload = json.dumps(body)
            all_headers["content-type"] = "application/json"
        conn = self.connect()
        try:
            conn.request(method, path, payload, all_headers)
            resp = conn.getresponse()
            if reader and resp.status == 200:
                return resp.status, reader(resp)
            return resp.status, resp.read(MAX_BODY)
        except (OSError, ValueError, http.client.HTTPException) as err:
            return 0, str(err).encode()
        finally:
            conn.close()


def error_text(raw):
    obj = parse_json(raw)
    if isinstance(obj, dict):
        err = obj.get("error")
        if isinstance(err, dict):
            err = err.get("message")
        for value in (err, obj.get("message"), obj.get("detail")):
            if isinstance(value, str) and value.strip():
                return one_line(value)
    return one_line(raw.decode("utf-8", "replace")) or "(empty body)"


# Header profiles


def user_agent(version):
    system = {"Darwin": "macos"}.get(platform.system(), platform.system().lower())
    arch = {"arm64": "aarch64", "AMD64": "x86_64"}.get(platform.machine(), platform.machine())
    return f"grok-shell/{version} ({system}; {arch})"


class Profile:
    def __init__(self, name, version, identifier="grok-shell", mode=None, extra=None):
        self.name, self.version, self.identifier, self.mode = name, version, identifier, mode
        self.extra = extra or {}

    def describe(self):
        text = f"{self.name}: version={self.version} identifier={self.identifier}"
        if self.mode:
            text += f" mode={self.mode}"
        if self.extra:
            text += " extra=" + ",".join(self.extra)
        return text

    def headers(self):
        headers = {
            "x-xai-token-auth": "xai-grok-cli",
            "x-grok-client-version": self.version,
            "x-grok-client-identifier": self.identifier,
        }
        if self.mode:
            headers.update({
                "x-authenticateresponse": "authenticate-response",
                "x-grok-client-mode": self.mode,
                "user-agent": user_agent(self.version),
            })
        return headers

    def listing_headers(self, user):
        headers = self.headers()
        if self.mode:
            if user.get("userId"):
                headers["x-userid"] = user["userId"]
            if user.get("email"):
                headers["x-email"] = user["email"]
        headers.update(self.extra)
        return headers

    def inference_headers(self, model, model_headers, no_override=False):
        headers = self.headers()
        if self.mode:
            conv, req = str(uuid.uuid4()), str(uuid.uuid4())
            headers.update({
                "x-grok-conv-id": conv,
                "x-grok-session-id": conv,
                "x-grok-req-id": req,
                "x-grok-turn-idx": "1",
            })
        headers.update(model_headers)
        headers.setdefault("x-grok-model-override", model)
        headers.update(self.extra)
        if no_override:
            headers.pop("x-grok-model-override", None)
        return headers


def build_profiles(args, installed):
    unified = installed if installed and installed.startswith("2.") else UNIFIED_CLI_VERSION
    legacy = installed if installed and installed.startswith("1.") else LEGACY_CLI_VERSION
    extra = {}
    for item in args.header:
        name, sep, value = item.partition(":")
        name, value = name.strip().lower(), value.strip()
        if not sep or not name:
            sys.exit(f"--header needs 'Name: value', got {item!r}")
        if name in ("authorization", "host", "content-length"):
            sys.exit(f"--header cannot set {name}")
        extra[name] = value
    if args.client_version or args.client_identifier or args.client_mode or extra:
        return [Profile("custom", args.client_version or unified,
                        args.client_identifier or "grok-shell",
                        args.client_mode or "interactive", extra)]
    return [
        Profile("droidproxy", DROIDPROXY_VERSION),
        Profile("cli-1", legacy, mode="interactive"),
        Profile("cli-2", unified, mode="interactive"),
        Profile("cli-2-headless", unified, mode="headless"),
        Profile("pager", legacy, identifier="grok-pager", mode="interactive"),
    ]


# Local Grok CLI


def grok_home():
    return Path(os.environ.get("GROK_HOME") or Path.home() / ".grok")


def installed_cli_version():
    binary = shutil.which("grok") or str(grok_home() / "bin" / "grok")
    if not os.path.exists(binary):
        return None, None
    try:
        out = subprocess.run([binary, "--version"], capture_output=True, text=True,
                             timeout=10, stdin=subprocess.DEVNULL).stdout.strip()
    except (OSError, subprocess.SubprocessError):
        return None, None
    match = re.search(r"\d+\.\d+\.\d+", out)
    return (match.group(0) if match else None), one_line(out, 120)


def report_local_cli(version_text):
    home = grok_home()
    say("== Local Grok CLI ==")
    say(f"version: {version_text or 'not found'}")
    auth = read_json(home / "auth.json")
    if isinstance(auth, dict) and auth:
        for scope, entry in auth.items():
            if not isinstance(entry, dict):
                continue
            for key in ("key", "refresh_token"):
                if isinstance(entry.get(key), str) and len(entry[key]) > 8:
                    SECRETS.add(entry[key])
            info = fields(entry, ("email", "auth_mode", "principal_type", "principal_id",
                                  "team_id", "team_name"))
            if not entry.get("email"):
                info = (info + " " + fields(jwt_claims(entry.get("key")), ("email", "sub"))).strip()
            kind = "Grok Build 2 sign-in" if scope.startswith("cursor::") else "other sign-in"
            say(f"sign-in [{kind}] {scope}: {info or '(no identity stored)'}")
    else:
        say(f"sign-in: none readable in {home / 'auth.json'}")
    if (home / "xai-subscription-route.json").exists():
        say("route: xai-subscription-route.json exists, so the CLI may be using cli-chat-proxy")
    elif version_text and "[unified]" in version_text:
        say("route: no saved SuperGrok route, so the CLI uses its default Grok Build service")
    cache = read_json(home / "models_cache.json")
    if isinstance(cache, dict) and isinstance(cache.get("models"), dict):
        say(f"cached models ({cache.get('origin', '?')}, {cache.get('fetched_at', '?')}): "
            + ", ".join(cache["models"]))
    say()


# Model listing


def pick(entry, *names):
    meta = entry.get("_meta") if isinstance(entry.get("_meta"), dict) else {}
    for source in (entry, meta):
        for name in names:
            if source.get(name) not in (None, ""):
                return source[name]
    return None


def parse_models(obj):
    data = obj.get("data") if isinstance(obj, dict) else None
    if not isinstance(data, list):
        return None
    models = []
    for entry in data:
        if not isinstance(entry, dict):
            continue
        model = pick(entry, "model", "modelId") or pick(entry, "id")
        if not isinstance(model, str):
            continue
        variants = entry.get("variants")
        variants = [v.get("model_id") or v.get("modelId") for v in variants if isinstance(v, dict)] \
            if isinstance(variants, list) else []
        extra = pick(entry, "extraHeaders", "extra_headers")
        extra = extra if isinstance(extra, dict) else {}
        extra = {k.lower(): v for k, v in extra.items()
                 if isinstance(v, str) and k.lower() not in ("authorization", "host")}
        models.append({
            "id": entry.get("id"),
            "model": model,
            "name": pick(entry, "name"),
            "context": pick(entry, "contextWindow", "context_window", "totalContextTokens"),
            "backend": pick(entry, "apiBackend", "api_backend"),
            "base": pick(entry, "baseUrl", "base_url"),
            "hidden": pick(entry, "hidden"),
            "variants": [v for v in variants if isinstance(v, str)],
            "headers": extra,
        })
    return models


def describe_model(m):
    text = m["model"]
    if m["id"] and m["id"] != m["model"]:
        text += f" (id={m['id']})"
    for key in ("name", "context", "backend", "base"):
        if m[key]:
            text += f" {key}={m[key]}"
    if m["hidden"]:
        text += " hidden"
    if m["variants"]:
        text += " variants=" + ",".join(m["variants"])
    if m["headers"]:
        text += " extraHeaders=" + ",".join(m["headers"])
    return text


def list_models(client, profiles, user):
    say("== Models listed by cli-chat-proxy ==")
    seen, listed, any_ok = {}, {}, False
    for profile in profiles:
        for path in ("/v1/models", "/v1/models-v2"):
            status, raw = client.request("GET", path, profile.listing_headers(user))
            models = parse_models(parse_json(raw)) if status == 200 else None
            label = f"[{profile.name}] GET {path}"
            if models is None:
                say(f"{label}: HTTP {status} {error_text(raw)}")
                continue
            any_ok = True
            lines = tuple(describe_model(m) for m in models)
            for m in models:
                listed.setdefault(m["model"], dict(m, profile=profile.name))
                # One variant is enough to learn whether variants are served.
                for variant in m["variants"][:1]:
                    listed.setdefault(variant, dict(m, model=variant, variants=[], profile=profile.name))
            if lines in seen:
                say(f"{label}: same as {seen[lines]}")
                continue
            seen[lines] = label
            say(f"{label}: {len(lines)} models")
            for line in lines:
                say(f"  {line}")
    say()
    return listed, any_ok


# Inference


def request_body(model):
    return {"model": model, "input": [{"role": "user", "content": "Reply with OK."}],
            "stream": True, "store": False}


def read_stream(resp):
    """Read until the model produces output or fails. Returns (ok, detail)."""
    if "event-stream" not in (resp.getheader("content-type") or ""):
        raw = resp.read(MAX_BODY)
        if re.match(rb"\s*(data|event):", raw):
            resp = io.BytesIO(raw)
        else:
            obj = parse_json(raw)
            if isinstance(obj, dict) and obj.get("error"):
                return False, error_text(raw)
            if (isinstance(obj, dict) and obj.get("status") in (None, "completed", "incomplete")
                    and isinstance(obj.get("output"), list) and obj["output"]):
                return True, f"served as {obj.get('model') or '?'}"
            return False, "unrecognized response: " + error_text(raw)
    served, total = None, 0
    while total < MAX_BODY:
        line = resp.readline(MAX_BODY)
        if not line:
            break
        total += len(line)
        if not line.startswith(b"data:"):
            continue
        raw = line[5:].strip()
        event = parse_json(raw)
        if not isinstance(event, dict):
            continue
        kind = str(event.get("type", ""))
        response = event.get("response") if isinstance(event.get("response"), dict) else {}
        served = response.get("model") or event.get("model") or served
        if kind in ("error", "response.failed") or event.get("error") or response.get("error"):
            source = json.dumps(response).encode() if response.get("error") else raw
            return False, "stream error: " + error_text(source)
        if kind.endswith(".delta") or kind in ("response.completed", "response.incomplete"):
            return True, f"served as {served or '?'}"
    return False, f"stream ended without output (model {served or '?'})"


def try_model(client, profile, model, listed, no_override):
    entry = listed.get(model, {})
    headers = profile.inference_headers(model, entry.get("headers", {}), no_override)
    status, result = client.request("POST", "/v1/responses", headers, request_body(model), read_stream)
    ok, detail = result if isinstance(result, tuple) else (False, error_text(result))
    say(f"  {'OK  ' if ok else 'FAIL'} [{profile.name}] {model}: HTTP {status} {detail}")
    return ok


def candidates_for(args, listed):
    if args.model:
        return list(dict.fromkeys(args.model))
    discovered = [m for m in listed if m not in DEFAULT_CANDIDATES and not KNOWN_MODEL.match(m)]
    discovered.sort(key=lambda m: not looks_like_grok5(m, listed[m]))
    if len(discovered) > MAX_DISCOVERED:
        say(f"Trying only {MAX_DISCOVERED} of {len(discovered)} unfamiliar listed models; "
            "use --model for the rest.")
    return DEFAULT_CANDIDATES + discovered[:MAX_DISCOVERED]


def run_trials(client, profiles, listed, args):
    say("== Inference probes (POST /v1/responses) ==")
    candidates = candidates_for(args, listed)
    main_profiles = [p for p in profiles if p.name in ("droidproxy", "cli-2", "custom")]
    control_ok = [try_model(client, p, CONTROL_MODEL, listed, args.no_override) for p in main_profiles]
    winners = []
    for index, model in enumerate(candidates):
        # The primary candidate and user-chosen ids go through every profile.
        targets = profiles if index == 0 or args.model else list(main_profiles)
        # Also use the profile that first listed this model.
        targets += [p for p in profiles
                    if p.name == listed.get(model, {}).get("profile") and p not in targets]
        for profile in targets:
            if try_model(client, profile, model, listed, args.no_override):
                winners.append((profile.name, model))
    say()
    return any(control_ok), winners


def looks_like_grok5(model, entry):
    return bool(re.search(r"grok[\s_-]*5", f"{model} {entry.get('name') or ''}", re.I))


def summarize(listed, listed_ok, trials):
    say("== Summary ==")
    grok5 = [m for m, e in listed.items() if looks_like_grok5(m, e)]
    if grok5:
        say("Grok 5 in the cli-chat-proxy listing: " + ", ".join(grok5))
    elif listed_ok:
        say("cli-chat-proxy lists no model named Grok 5 for this sign-in.")
    else:
        say("Could not read the cli-chat-proxy model listing.")
    if trials is None:
        return
    control_ok, winners = trials
    if winners:
        for profile, model in winners:
            say(f"WORKS: {model} with profile [{profile}]")
    elif control_ok:
        say(f"The control ({CONTROL_MODEL}) works and every candidate was refused.")
        say("Run `grok models` in the Grok CLI. If Grok 5 appears only there, this account's "
            "access most likely lives on the separate Grok Build service.")
    else:
        say(f"The control ({CONTROL_MODEL}) failed too, so these refusals say nothing about Grok 5.")


def parse_args(argv):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--model", action="append", default=[], help="candidate id to try (repeatable)")
    p.add_argument("--list-only", action="store_true", help="skip inference probes")
    p.add_argument("--client-version", help="test one custom profile with this x-grok-client-version")
    p.add_argument("--client-identifier", help="test one custom profile with this x-grok-client-identifier")
    p.add_argument("--client-mode", help="test one custom profile with this x-grok-client-mode")
    p.add_argument("--header", action="append", default=[], metavar="'Name: value'",
                   help="add a header to the custom profile (repeatable)")
    p.add_argument("--no-override", action="store_true", help="omit x-grok-model-override")
    p.add_argument("--auth-file", help="use this Grok credential file instead of the active one")
    p.add_argument("--auth-dir", default=str(Path.home() / ".cli-proxy-api"))
    p.add_argument("--droidproxy-port", type=int, default=8317)
    return p.parse_args(argv)


def main(argv=None, client_factory=Client):
    args = parse_args(argv)
    path, creds, count = load_credentials(args.auth_dir, args.auth_file)
    if not creds:
        say(f"No enabled Grok sign-in found in {args.auth_file or args.auth_dir}. "
            "Connect Grok in DroidProxy first.")
        return 2
    if seconds_left(creds) < REFRESH_MARGIN_S:
        say("The saved access token is stale; asking DroidProxy to refresh it.")
        ask_droidproxy_to_refresh(args.droidproxy_port)
        path, creds, count = load_credentials(args.auth_dir, args.auth_file)
        if not creds or seconds_left(creds) <= 0:
            say("The token is still expired. Start DroidProxy, or reconnect Grok, and run this again.")
            return 2

    installed, version_text = installed_cli_version()
    profiles = build_profiles(args, installed)
    client = client_factory(creds["access"])

    say("== DroidProxy Grok sign-in ==")
    say(f"file: {path}")
    if count > 1:
        say(f"{count} Grok sign-ins are enabled; this is the newest. Use --auth-file to test another.")
    say(f"saved email: {creds.get('email') or '?'}")
    claims = fields(jwt_claims(creds["access"]),
                    ("sub", "principal_type", "principal_id", "team_id", "scope"))
    if claims:
        say(f"token claims: {claims}")
    status, raw = client.request("GET", "/v1/user?include=subscription",
                                 profiles[0].listing_headers({}))
    user = parse_json(raw) if status == 200 else None
    if isinstance(user, dict):
        say("user: " + fields(user, ("email", "userId", "principalType", "principalId", "teamId",
                                     "teamName", "organizationId", "subscriptionTier",
                                     "userBlockedReason", "teamBlockedReasons")))
    else:
        user = {}
        say(f"user: HTTP {status} {error_text(raw)}")
    say()

    report_local_cli(version_text)
    say("== Header profiles ==")
    for profile in profiles:
        say(profile.describe())
    say()

    listed, listed_ok = list_models(client, profiles, user)
    trials = None if args.list_only else run_trials(client, profiles, listed, args)
    summarize(listed, listed_ok, trials)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit(130)
