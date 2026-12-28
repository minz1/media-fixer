import json
import os
import sys
from concurrent.futures import ThreadPoolExecutor

from playwright.sync_api import sync_playwright

BASE = f"http://127.0.0.1:{os.environ.get('E2E_PORT', '18080')}/media"
HERE = os.path.dirname(os.path.abspath(__file__))
STATE = os.environ.get("E2E_STATE_DIR", os.path.join(HERE, "state"))
SEED = json.load(open(os.path.join(STATE, "seed.json")))
SEED_LATE = json.load(open(os.path.join(STATE, "seed-late.json")))
IDS = {**SEED["ids"], **SEED_LATE["ids"]}
SEED["statuses"] = {**SEED["statuses"], **SEED_LATE["statuses"]}

PAGES = {
    "incidents": "/",
    "incident": f"/incidents/{IDS['incident']}",
    "incident-blocked": f"/incidents/{IDS['blocked']}",
    "incident-investigating": f"/incidents/{IDS['investigating']}",
    "incident-audio": f"/incidents/{IDS['audio']}",
    "transcript": f"/incidents/{IDS['incident']}/transcript",
    "transcript-blocked": f"/incidents/{IDS['blocked']}/transcript",
    "transcript-investigating": f"/incidents/{IDS['investigating']}/transcript",
    "selftest": "/selftest",
    "maintenance": "/maintenance",
    "settings-sweep": "/maintenance#settings-sweep",
    "settings-stuck": "/maintenance#settings-stuck",
    "settings-timers": "/maintenance#settings-timers",
    "health": "/health",
    "monitoring": "/monitoring",
    "monitoring-show": "/monitoring/3",
}
SCHEMES = ("light", "dark")
VIEWPORTS = (("desk", 1280), ("phone", 390))


def shoot(out, scheme, tag, width):
    with sync_playwright() as pw:
        br = pw.chromium.launch()
        pg = br.new_page(color_scheme=scheme, viewport={"width": width, "height": 900})
        for name, path in PAGES.items():
            pg.goto(BASE + path, wait_until="load")
            pg.wait_for_timeout(800)
            pg.screenshot(path=f"{out}/{name}-{scheme}-{tag}.png", full_page=True)
        br.close()


def main(out):
    os.makedirs(out, exist_ok=True)
    combos = [(scheme, tag, width) for scheme in SCHEMES for tag, width in VIEWPORTS]
    with ThreadPoolExecutor(len(combos)) as pool:
        list(pool.map(lambda c: shoot(out, *c), combos))


if __name__ == "__main__":
    main(sys.argv[1])
