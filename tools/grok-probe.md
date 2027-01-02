# Checking Grok 5 Beta on cli-chat-proxy

> **Note:** To use Grok 5, choose **Sign in with Grok Build** under Grok in DroidProxy, or run `droidproxy login grok`. This page covers only the legacy SuperGrok sign-in. While a Grok Build sign-in is active, Grok 5 requests sent through DroidProxy go to Grok Build, so disable that account first if you want to test the legacy route through DroidProxy.

With the legacy sign-in, DroidProxy sends Grok requests to `cli-chat-proxy.grok.com` with a SuperGrok / X Premium+ OAuth token. The Grok Build app and the Grok Build 2.x CLI sign in separately and use a different service by default (`api2.cursor.sh`). The 2.x CLI uses `cli-chat-proxy` only for the optional "Use your SuperGrok" / "Use your X Premium+" route. So Grok 5 Beta can work in Grok Build while `cli-chat-proxy` answers 404 for the same person.

`grok-5-beta` is the id in both the [API docs](https://docs.grok.com/developers/grok-5-beta) and the [Grok Build docs](https://docs.grok.com/build/agents-window/models/grok-5-beta). The `-build` suffix seen in `grok-4.7-build` is the name in the response; the request id is still `grok-4.7`.

## Run the probe

Start DroidProxy with Grok connected, then from a checkout of this repo:

```bash
python3 tools/grok_probe.py
```

The probe needs only Python 3 and works with an installed DroidProxy, without a rebuild. It:

1. Shows which account and team DroidProxy's Grok sign-in belongs to, and which sign-ins the local Grok CLI has saved.
2. Lists the models `cli-chat-proxy` offers under DroidProxy's headers and under the headers of Grok CLI 1.x and 2.x.
3. Sends one short request to `grok-4.7` as a control, then to `grok-5-beta`, `grok-5-beta-576k`, and up to five unfamiliar listed models.

It sends the token only to `cli-chat-proxy.grok.com`, never prints it, and never writes credential files. The output does include email addresses and team ids.

## Try your own candidates

```bash
# Specific ids (repeat --model)
python3 tools/grok_probe.py --model grok-5-beta --model some-other-id

# One custom set of client headers
python3 tools/grok_probe.py --model grok-5-beta --client-version 2.0.31 \
  --client-identifier grok-shell --client-mode interactive --header 'x-example: 1'

# Only list models, or send requests without x-grok-model-override
python3 tools/grok_probe.py --list-only
python3 tools/grok_probe.py --model grok-5-beta --no-override
```

An id that starts with `grok-` can also go straight through the running DroidProxy, which always uses its own client headers:

```bash
curl -sS http://localhost:8317/v1/responses -H 'Content-Type: application/json' \
  -d '{"model":"grok-5-beta-576k","input":"Reply with OK.","stream":true}'
```

## Read the result

Compare with what the Grok CLI offers:

```bash
grok --version
grok models
```

| Probe result | Meaning |
| --- | --- |
| `WORKS: <id> with profile [droidproxy]` | That id works with DroidProxy's current headers. |
| `WORKS` only with another profile | The proxy depends on the client headers of that profile. |
| Control works, every candidate fails, and `grok models` lists Grok 5 | Access most likely lives on the separate Grok Build service. |
| Control fails | Fix the sign-in or connection first. The other failures are inconclusive. |

If the email or team under "DroidProxy Grok sign-in" differs from the account you use in Grok Build, reconnect Grok in DroidProxy with that account.
