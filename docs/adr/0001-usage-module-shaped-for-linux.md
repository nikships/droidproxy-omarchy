# The usage module is shaped for Linux, not copied from the Mac app

The Linux daemon was ported file for file from the macOS app (`OAuthUsageTracker`, `OAuthUsageCache`, and the account signature in `SettingsView`), and its comments cite macOS parity. We keep parity for what users and agents see (**Usage card** text, the `/droidproxy/usage` endpoint, and the `usage-cache.json` format), but one usage module now owns every decision about when an **Account**'s usage is fetched again: the daemon only hands it the current accounts. Three stale-card bugs in a row (#17, #18, #24) each patched a different copy of that decision, so copying the Mac structure kept reintroducing the bug. Usage changes from the Mac app are now translated into this module, not copied.

## Considered Options

- **Keep file-for-file parity with the Mac app.** Mac changes port with less thought, but the refetch decision stays split across the daemon's account signature, the tracker, and the cache, and each new trigger for a stale error needs a patch in a different place.
