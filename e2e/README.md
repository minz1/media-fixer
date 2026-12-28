Browser harness for the dashboard: fake Sonarr/Radarr, a seeded database, a real server and Playwright.

    nix develop .#e2e -c e2e/run.sh walk
    nix develop .#e2e -c e2e/run.sh shots e2e/shots/before

`walk` asserts every page loads clean in light/dark and desktop/phone; `shots` writes one PNG per page, scheme and width.
State (db, config, logs) lives in `e2e/state/`, screenshots in `e2e/shots/`; both are git-ignored. The config uses dummy keys only.
Default ports are 18080, 18989 and 18878; when one is taken, set `E2E_PORT`, `E2E_SONARR_PORT` and `E2E_RADARR_PORT`.
