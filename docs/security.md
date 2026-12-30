# Security model and release operations

This document is the operator contract for the hardened Gitea Pages release.
Treat a failure of any gate in this document as a release blocker.

## Trust model

- A **hook key is an identifier** for exactly one registered Gitea hook. It is
  not a bearer credential and is never sufficient to authorize a delivery.
- A **hook secret authenticates one scope** (a personal account or one named
  organization) by HMAC verification of the exact request body. Secrets are
  independently generated and are never shared between scopes.
- **OAuth tokens never come from payload identity.** A webhook body cannot
  select an OAuth grant or its permissions. The saved SQLite grant belongs
  to the registered hook scope.
- **Gitea API metadata is canonical.** The Deployer resolves the hook scope and
  repository through Gitea before it accepts an owner, repository ID, clone URL,
  or visibility claim. Payload fields are assertions to verify, not authority.
- **Static repository content is untrusted.** It is copied as data only:
  symlinks, unsafe paths, oversized publications, executable permissions, and
  Git metadata are rejected or stripped before publication. Nginx also blocks
  hidden paths and serves the publication volume read-only.
- The Deployer has **no Docker socket or SSH key**. It has no published host
  port, runs unprivileged with a root-owned executable and no Linux
  capabilities. Its root filesystem is writable so that temporary clones use the
  container layer; Nginx keeps a read-only root filesystem. Deployer can reach
  Gitea only through its egress network. Nginx is the sole service that publishes a host port; it reaches Deployer only on the
  private backend network.

Organization hooks are enabled by default through the approved administrator
token pool. Set `ENABLE_ORGANIZATION_HOOKS=true` to preserve that automatic
registration behavior; operators may explicitly disable it for installations
that choose to serve personal repositories only.

## Credentials and control access

OAuth client credentials, OAuth grants, and hook credentials are stored in
plaintext SQLite. The database also holds an automatically generated random
value for signing sessions and deployment records. Restrict and back up the
Deployer data volume. An optional `.env` OAuth client secret only seeds a new
database; prefer entering it through `/config` after deployment.

The application does not authenticate administrators for its control pages.
Operations must restrict the Pages control host, including `/config`, `/status`,
and `/sites`, to administrators while allowing Gitea's webhook deliveries and
the OAuth callback to reach their endpoints. Rotate a hook credential by
updating the corresponding Gitea hook, verifying a signed delivery, and then
retiring the previous credential. A Gitea target or OAuth client change through
`/config` clears existing grants and hook credentials on manual reload.

## Incident response

### Suspected token compromise

1. Disable the affected Gitea OAuth grant and hook immediately; do not infer
   the affected account from a webhook payload.
2. Revoke the OAuth token in Gitea, remove the SQLite token row, and rotate
   that hook's key and secret.
3. Inspect Gitea audit logs, Deployer logs, hook deliveries, and publication
   timestamps for the affected scope. Preserve the evidence and deploy a known
   good static revision if publication changed.
4. Require the owner to complete OAuth again before registering a replacement
   hook. Rotate the OAuth client secret as well if client compromise is
   possible.

### Forged-hook response

1. Preserve the request metadata and response status; do not log its body or
   signature value.
2. Confirm that the hook key, HMAC secret, and canonical Gitea metadata agree.
   A missing or mismatched value is an authentication event, not a deploy retry.
3. Rate-limit or block the source at the external proxy if the event repeats.
   Rotate only the implicated scope's hook credential after preserving evidence.
4. Check that no Git invocation or published-file change occurred; restore the
   last known good publication if any integrity check fails.

### Disk-exhaustion response

1. Stop new deployments by stopping Deployer; keep Nginx running so existing
   static sites remain available.
2. Measure the Pages volume, the Deployer data volume, and the container layer,
   preserve logs, and remove only confirmed temporary clone directories
   (`/var/cache/deployer/clone-work/` in the container, cleared at startup and
   discarded with the container) or obsolete releases according to retention
   policy. Do not delete live site roots as a first response.
3. Increase capacity or lower `MAX_SITE_SIZE_MB`, `MAX_REPOSITORY_SIZE_MB`, and
   concurrency as needed, then verify free space and an atomic test deployment
   before restarting Deployer.

## Unsupported legacy credentials

The runtime has no compatibility path for earlier database schemas or shared
webhook secrets. Start with a fresh Deployer data volume and complete OAuth
again. Preserve the published Pages directory separately if
existing static content must remain available during that process.

## Release evidence

Before release, run the Security release gate workflow and retain its logs.
For the production change, record image digests and successful delivery IDs.
Do not run `git clean -fdx` as part of this process;
`git clean -ndx` is preview-only.
