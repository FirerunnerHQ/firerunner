### Fixed

- A tier no longer stops taking jobs for good when GitHub's Actions service
  rejects its cached admin token (`401 InvalidTokenException`) when the tier
  opens or reopens its message session. firerunner replaces that client, which
  fetches a fresh token, and retries once at once. If the fresh token is
  rejected too, it logs an error and keeps reconnecting with backoff. JIT
  config generation drops a client whose token was rejected the same way.
  Credentials GitHub itself rejects still stop the tier. Before, the tier
  stayed `failed` until the daemon restarted, and its jobs queued.
