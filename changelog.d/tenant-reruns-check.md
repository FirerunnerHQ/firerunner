### Added

- With `--rerun-interrupted`, firerunner now checks each tenant's own App installation for Actions: write when the tenant starts, and then from time to time. Before, only the install's own installation was checked, so a tenant whose installation had not accepted the permission found out only when an interrupted job's re-run was refused.
  - `firerunner status` names such a tenant, and `firerunner doctor` warns about it (`tenant-reruns`).
  - Once the installation accepts the permission, the warning clears within 10 minutes.
