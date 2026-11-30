### Fixed

- A tenant's machines left by a daemon that crashed are now ended even when no daemon serves that tenant again. Before, an idle hot runner could keep running, and being billed, indefinitely.
  - While a daemon holds a tenant but serves none of its tiers, its reaper still sweeps. That covers a tenant none of whose tiers is within its limits, and one between the tries of a start that fails, such as after its App installation was suspended.
  - With no scale set to ask, the reaper deregisters no runner, so a machine ends at the tenant's lifetime, or at once while the tenant is suspended.
