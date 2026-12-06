---
name: setup
description: Sign in to Nearic after installing the plugin, or resume installation setup.
disable-model-invocation: true
---

Run the local nearic_login tool immediately when the user starts setup. No terminal, account lookup, BOX selection, ping or conversation connection is needed.

On authorization_pending, **send the user the clickable verificationUri immediately**, with userCode, installationId and fingerprint to compare before approval. They can open it on another device. Never ask for a password or token. Respect retryAfterMs and poll nearic_login again while waiting. If the user stops, stop polling. If interrupted, resume with the same tool. Do not repeat the invitation unless it changes.

On authorized, say that sign-in is complete and the user can ask to connect a BOX in any conversation. On denial, expiry or revocation, offer a new sign-in. On check_owner_access or installation_unavailable, show the returned recovery guidance. Report other failures accurately. Never switch integrations or sign out to repair an error.
