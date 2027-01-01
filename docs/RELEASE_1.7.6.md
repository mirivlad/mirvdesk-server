# MirvDesk Server 1.7.6

## Fixes

- Renew a valid session on each authenticated API request while keeping the
  original 30-day TTL as an idle expiry measured from the last authenticated
  request. There is no background keepalive, so an idle session still expires
  after 30 days.
- Never extend a session during logout. Logout, password changes, account
  disabling and administrative revocation continue to invalidate sessions
  immediately.
- Return HTTP 503 instead of 401 when session storage cannot be checked, so a
  temporary database error does not force clients to sign out.

## Updating

Image: `ghcr.io/mirivlad/mirvdesk-server:1.7.6`

For existing Portainer stacks, re-pull the image and redeploy, retaining the
current persistent `/data` volume and all network/reverse-proxy settings.
The web panel remains available at `https://YOUR-API-HOST/admin/`.

No database migration is required. The matching MirvDesk client 1.7.9 release
includes the client-side session and OIDC login fixes.
