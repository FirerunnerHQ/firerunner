### Fixed

- A tier no longer stops taking jobs for good when GitHub's Actions service
  rejects its cached admin token (`401 InvalidTokenException`) on a session
  reconnect. firerunner now replaces the session client, which fetches a fresh
  token, and keeps reconnecting with backoff. Only credentials GitHub itself
  rejects still stop the tier. Before, the tier stayed `failed` until the daemon
  restarted, and its jobs queued.
