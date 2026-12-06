### Changed

- A spot option (type and subnet) that AWS took an instance back from now backs off for 15 minutes, doubling up to 2 hours while interruptions keep coming, instead of 30 seconds. A successful launch there no longer ends the backoff.
  - Before, the next launch there usually succeeded, cleared it, and was taken back in turn.
  - On one deployment, a launch 1 to 5 minutes after an interruption on its option was taken back 24% of the time, against 4% after 4 hours.
  - Such options are still tried, after the others in their market and before on-demand.
