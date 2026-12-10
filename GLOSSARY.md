# DroidProxy for Omarchy

A local proxy that lets Factory Droid use the user's own provider subscriptions, with a bar panel that shows each account's quota.

## Language

### Accounts

**Provider**:
A subscription service DroidProxy sends requests to: Codex, Claude, Grok, Meta, or Antigravity.
_Avoid_: backend, vendor

**Account**:
One signed-in identity for a **Provider**, created when the user logs in.
_Avoid_: auth file, credential, user

**Re-login**:
Replacing an **Account**'s credential in place by signing in again.
_Avoid_: reconnect, re-auth

### Usage

**Usage card**:
What the panel shows for one **Account**: its **Quota windows**, when they reset, and its latest error, if any.
_Avoid_: quota row, usage row

**Quota window**:
A period over which a **Provider** limits an **Account**'s use, such as the 5-hour or weekly window.
_Avoid_: limit, bucket

**Polling allowance**:
The minimum time between two usage requests for one **Account**, set per **Provider** so DroidProxy stays under the provider's rate limit.
_Avoid_: budget, interval, cooldown

**Rate-limit backoff**:
The longer wait that follows a **Provider** refusing a usage request as too frequent. It outlasts a **Re-login**.
_Avoid_: throttle

**Unreachable**:
A usage request that failed before reaching the **Provider**, because the host name did not resolve or no connection opened. It costs no **Polling allowance**.
_Avoid_: offline, network error

**Stale error**:
An error on a **Usage card** that no longer describes the **Account**, because the network came back, a **Re-login** happened, or the **Polling allowance** has passed.
_Avoid_: stuck error, old error
