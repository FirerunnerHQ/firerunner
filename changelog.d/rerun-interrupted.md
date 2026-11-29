### Added

- `--rerun-interrupted` (`FR_RERUN_INTERRUPTED`, off by default): firerunner re-runs a job that failed because AWS took back its spot instance. You no longer need to click **Re-run failed jobs**.
  - GitHub re-runs a job only once its whole run has completed, so firerunner waits for the run, for up to 24 hours.
  - It re-runs the run's failed jobs, as **Re-run failed jobs** does, so the jobs a fail-fast matrix cancelled come back too.
  - It re-runs nothing in five cases, and its log says which: a person cancelled the run, someone re-ran it already, the job did not fail, another job failed on its own, or the run is at its third attempt.
  - It needs the GitHub App's repository **Actions: write** permission, or a PAT that may re-run workflows. `firerunner doctor` checks for it.
  - Pending re-runs are held in memory, so a restart, a tenant reload or a hand-off to another shard drops them.
