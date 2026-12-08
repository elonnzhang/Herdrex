Leave running Rex and Herdr servers and sessions alone. Run live tests, push releases, or change the Homebrew tap only on explicit request.
Use an isolated Rex config for plugin tests.
Several agent sessions may edit this checkout at once: stage only your own hunks.
Release with `scripts/release.sh vX.Y.Z` when asked; it also bumps the Homebrew tap.
