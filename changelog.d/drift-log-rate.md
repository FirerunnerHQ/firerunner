### Changed

- A scale set drift that lasts, such as GitHub listing more runners than firerunner tracks, is no longer logged every 10 seconds.
  - firerunner logs it when it starts or changes, again every 10 minutes while it lasts (with how long it has lasted), and once at Info when it clears.
  - `firerunner status` and `doctor` still show the current drift.
