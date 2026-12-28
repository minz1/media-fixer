import json
import os
import sys
import urllib.request
from concurrent.futures import ThreadPoolExecutor

from playwright.sync_api import TimeoutError as PlaywrightTimeout
from playwright.sync_api import sync_playwright

from shots import BASE, PAGES, SCHEMES, SEED, STATE, VIEWPORTS

SONARR = f"http://127.0.0.1:{os.environ.get('E2E_SONARR_PORT', '18989')}"
SHOTS = os.path.join(STATE, "shots")
os.makedirs(SHOTS, exist_ok=True)

EXPECT = {
    "incident": ["Link Click S01E02 will not play"],
    "monitoring": ["Samurai Champloo"],
    "incident-audio": ["Bazarr offline", "Seerr degraded", "Current vs candidates", "Target file is readable", "+80"],
    "maintenance": ["Pack sweep", "Stuck queue", "Grabs / 24 h", "Stuck seasons"],
    "settings-sweep": ["Pack sweep", "Stuck queue", "Incident timers", "Max grabs"],
    "settings-stuck": ["Import timeout"],
    "settings-timers": ["Download tracking"],
    "health": ["Capabilities", "Services", "Playback diagnosis", "Pack sweep", "Sonarr", "Deep tool check"],
    "selftest": ["Capabilities", "Deep tool check"],
}

POLL_JS = """
(url) => {
  const el = document.getElementById("stuck-results");
  el.setAttribute("hx-get", url);
  el.setAttribute("hx-trigger", "every 1s");
  el.setAttribute("hx-swap", "outerHTML");
  htmx.process(el);
}
"""

CONTRAST_JS = r"""
() => {
  const cv = document.createElement("canvas");
  cv.width = cv.height = 1;
  const cx = cv.getContext("2d", { willReadFrequently: true });
  const rgba = (css) => {
    cx.clearRect(0, 0, 1, 1);
    cx.fillStyle = "#000";
    cx.fillStyle = css;
    cx.fillRect(0, 0, 1, 1);
    const d = cx.getImageData(0, 0, 1, 1).data;
    return [d[0], d[1], d[2], d[3] / 255];
  };
  const lum = ([r, g, b]) => {
    const f = (c) => { c /= 255; return c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4; };
    return 0.2126 * f(r) + 0.7152 * f(g) + 0.0722 * f(b);
  };
  const probe = document.createElement("div");
  probe.style.backgroundColor = "Canvas";
  document.body.appendChild(probe);
  const canvasBg = rgba(getComputedStyle(probe).backgroundColor);
  probe.remove();
  const bgOf = (el) => {
    for (let e = el; e; e = e.parentElement) {
      const c = rgba(getComputedStyle(e).backgroundColor);
      if (c[3] > 0.5) return c;
    }
    return canvasBg;
  };
  const name = (el) => el.tagName.toLowerCase() + (el.id ? "#" + el.id : "") +
    (el.className && typeof el.className === "string" ? "." + el.className.trim().split(/\s+/).join(".") : "");
  const bad = [];
  for (const el of document.body.querySelectorAll("*")) {
    if (["SCRIPT", "STYLE", "OPTION"].includes(el.tagName) || el.closest(":disabled, [hidden]")) continue;
    const text = [...el.childNodes].filter((n) => n.nodeType === 3).map((n) => n.textContent).join("").trim();
    if (!text) continue;
    const r = el.getBoundingClientRect();
    const st = getComputedStyle(el);
    if (!r.width || !r.height || st.visibility === "hidden" || st.display === "none") continue;
    if (el.closest("details:not([open]) > :not(summary)")) continue;
    const fg = rgba(st.color);
    const l1 = lum(fg), l2 = lum(bgOf(el));
    const ratio = (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
    const px = parseFloat(st.fontSize), bold = parseInt(st.fontWeight, 10) >= 700;
    const need = px >= 24 || (bold && px >= 18.66) ? 3 : 4.5;
    if (ratio < need) bad.push(`${name(el)} ${JSON.stringify(text.slice(0, 40))} ${ratio.toFixed(2)}`);
  }
  return bad;
}
"""


def layout(pg, where):
    out = []
    sw, iw = pg.evaluate("[document.documentElement.scrollWidth, window.innerWidth]")
    if sw > iw:
        out.append(f"{where}: scrolls sideways, scrollWidth {sw} > {iw}")
    bad = pg.evaluate(CONTRAST_JS)
    if bad:
        out.append(f"{where}: {len(bad)} low-contrast texts:\n  " + "\n  ".join(bad))
    return out


def check(cond, msg):
    if not cond:
        sys.exit(f"FAIL: {msg}")


def armed_click(button):
    el = button.element_handle()
    el.click()
    check("is-armed" in (el.get_attribute("class") or ""), "first click did not arm the confirm")
    el.click()


def expect_ok(pg, want):
    pg.wait_for_selector("#notice p")
    got = pg.inner_text("#notice")
    check(want in got and pg.locator("#notice p.notice-ok").count() == 1, f"notice is {got!r}, want {want!r}")


def writes():
    with urllib.request.urlopen(SONARR + "/_writes", timeout=5) as r:
        return json.load(r)


def import_and_grab(br):
    for scheme in SCHEMES:
        for tag, width in VIEWPORTS:
            pg = br.new_page(color_scheme=scheme, viewport={"width": width, "height": 900})
            pg.set_default_timeout(10000)
            pg.goto(BASE + "/monitoring/3", wait_until="load")
            pg.locator("form[hx-post$='/import/propose'] button").first.click()
            pg.wait_for_selector("form[hx-post$='/import'] input[name=row]", timeout=10000)
            check("Nothing is imported until you confirm" in pg.inner_text("body"), "proposal lacks the confirm line")
            check(pg.locator("input[name=row]:checked").count() == 2, "the two clean mapped files are not the ticked ones")
            check(pg.locator("input[name=row]:not(:checked)").count() == 1, "the Sample row is ticked or missing")
            for msg in layout(pg, f"proposal {scheme} {tag}"):
                check(False, msg)
            pg.screenshot(path=f"{SHOTS}/proposal-{scheme}-{tag}.png", full_page=True)
            if (scheme, tag) == ("light", "desk"):
                armed_click(pg.locator("form[hx-post$='/import'] button[type=submit]"))
                expect_ok(pg, "Import started")
                imports = [w for w in writes() if w.get("name") == "ManualImport"]
                check(len(imports) == 1, f"{len(imports)} ManualImport commands, want 1")
                check(len(imports[0]["files"]) == 2, "ManualImport did not carry the two ticked files")
            armed_click(pg.locator("form[hx-post$='/releases'] button").first)
            pg.wait_for_selector("#monitor-show table button:has-text('Grab'), #monitor-show .empty, #monitor-show .notice-err", timeout=15000)
            check(pg.locator("button:has-text('Grab')").count() > 0, "Find releases listed nothing to grab")
            for msg in layout(pg, f"releases {scheme} {tag}"):
                check(False, msg)
            height = pg.evaluate("document.documentElement.scrollHeight")
            check(height < 5000, f"releases {scheme} {tag}: the list makes the page {height}px tall")
            pg.screenshot(path=f"{SHOTS}/releases-{scheme}-{tag}.png", full_page=True)
            if (scheme, tag) == ("light", "desk"):
                armed_click(pg.locator("button:has-text('Grab')").first)
                expect_ok(pg, "Grabbed.")
                posts = [w for w in writes() if w.get("kind") == "release"]
                check(len(posts) == 1, f"{len(posts)} release POSTs, want 1")
            pg.close()


def maintenance_views(pg):
    pg.goto(BASE + "/maintenance#settings-sweep", wait_until="load")
    guard = pg.locator("#maint-guard")
    grabs = pg.locator("#timer-max_grabs")
    before = grabs.input_value()
    grabs.fill("7")
    pg.click("[data-maint-view=overview]")
    check(guard.is_visible() and "Pack sweep" in guard.inner_text(), "leaving dirty settings shows no confirm")
    check(grabs.is_visible(), "dirty settings were left without a confirm")
    for msg in layout(pg, "dirty settings"):
        check(False, msg)
    pg.click("[data-guard=stay]")
    check(not guard.is_visible() and grabs.input_value() == "7", "Keep editing lost the change")
    pg.click("[data-maint-section=stuck]")
    pg.click("[data-guard=discard]")
    check(pg.locator("#timer-min_age_hours").is_visible(), "Discard did not open the other section")
    check(grabs.input_value() == before, "Discard kept the change")

    # Dirty settings also guard leaving Maintenance via top-level links.
    min_age = pg.locator("#timer-min_age_hours")
    min_age.fill("5")
    pg.locator(".tabs .tab", has_text="Health").click()
    check(guard.is_visible() and "Stuck queue" in guard.inner_text(), "leaving Maintenance via tab link bypassed dirty guard")
    pg.click("[data-guard=discard]")
    pg.wait_for_url("**/health")
    pg.goto(BASE + "/maintenance", wait_until="load")

    dry = pg.locator("#stuck-queue [data-proxy=dry_run]")
    was = dry.is_checked()
    pg.route("**/stuck-queue/settings", lambda r: r.abort())
    dry.click()
    pg.wait_for_selector("#notice p.notice-err")
    check(dry.is_checked() == was and dry.is_enabled(), "a failed switch does not go back")
    pg.unroute("**/stuck-queue/settings")
    for want in (not was, was):
        with pg.expect_response("**/stuck-queue/settings"):
            dry.click()
        pg.wait_for_selector("#notice p.notice-ok")
        pg.reload(wait_until="load")
        check(dry.is_checked() == want, "the overview switch was not saved")


def health(pg):
    pg.goto(BASE + "/health", wait_until="load")
    pg.evaluate("document.getElementById('health-status').dataset.beforeRefresh = '1'")
    held = []
    pg.route("**/health/refresh", lambda r: held.append(r))
    btn = pg.locator("button[hx-post$='/health/refresh']")
    btn.click()
    pg.wait_for_timeout(300)
    check(btn.is_disabled() and len(held) == 1, "health Refresh not disabled while running")
    with pg.expect_response("**/health/refresh") as got:
        held[0].continue_()
    check(got.value.status == 200, f"health refresh: HTTP {got.value.status}")
    pg.wait_for_function("!document.querySelector(\"button[hx-post$='/health/refresh']\").disabled")
    pg.unroute("**/health/refresh")
    check(
        pg.evaluate("!document.getElementById('health-status').dataset.beforeRefresh"),
        "health refresh did not replace #health-status",
    )
    check(pg.locator("#health-status").count() == 1, "health refresh lost or doubled #health-status")
    check(pg.locator("#health-status .cap").count() == 7, "health page does not list 7 capabilities")
    check(pg.locator("#health-status tbody tr").count() == 9, "health page does not list 9 services")
    check(not pg.locator("form[hx-post$='/selftest/run']").is_visible(), "the deep check is open by default")
    pg.click("summary:has-text('Deep tool check')")
    check(pg.locator("form[hx-post$='/selftest/run'] .switch").is_visible(), "the deep check has no writes switch")
    # Tooltips must not inject inline style attributes.
    info = pg.locator(".info[data-tip]").first
    if info.count() > 0:
        info.hover()
        check(pg.evaluate("document.querySelectorAll('[style]').length === 0"), "hovering .info injected inline style")
    for msg in layout(pg, "deep check"):
        check(False, msg)


def workbench(pg):
    pg.goto(BASE + "/", wait_until="load")
    rows = pg.locator("#incidents-list tr[data-row-id]:visible")
    titles = lambda: [t.strip() for t in rows.locator(".row-link").all_inner_texts()]
    check("/health" in (pg.locator("#health-card a").get_attribute("href") or ""), "no Health card on the workbench")
    pg.select_option("#incident-sort", "title")
    check(titles() == sorted(titles(), key=str.lower), f"not sorted by title: {titles()}")
    pg.select_option("#incident-sort", "action")
    check(rows.first.get_attribute("data-bucket") == "needs_action", "Needs action does not sort first")
    pg.click("[data-group=show]")
    heads = pg.locator(".group-row:visible")
    check(any("Link Click" in h and "2" in h for h in heads.all_inner_texts()), "By show does not group Link Click")
    for msg in layout(pg, "grouped incidents"):
        check(False, msg)
    pg.click("[data-filter-what=audio]")
    check(rows.count() == 1 and "AUDIO" in rows.first.inner_text(), "the Audio chip does not leave one AUDIO row")
    check(heads.count() == 1, "empty groups stay visible")
    pg.reload(wait_until="load")
    check(pg.locator("[data-group=show]").get_attribute("aria-pressed") == "true", "grouping lost on reload")
    pg.click("[data-group=flat]")
    pg.select_option("#incident-sort", "newest")
    check(pg.locator(".group-row").count() == 0, "group rows left in the flat list")


def interactions(br):
    pg = br.new_page(viewport={"width": 1280, "height": 900})
    pg.set_default_timeout(10000)
    pg.goto(BASE + "/maintenance", wait_until="load")
    check(pg.locator("#maint input[type=number]:visible").count() == 0, "the overview shows numeric inputs")
    held = []
    pg.route("**/stuck-queue/run", lambda r: held.append(r))
    btn = pg.locator("form[hx-post$='/stuck-queue/run'] button")
    btn.click()
    pg.wait_for_timeout(300)
    check(btn.is_disabled(), "stuck-queue Run button not disabled while running")
    check("htmx-request" in (pg.get_attribute("#progress", "class") or ""), "#progress lacks htmx-request")
    check(len(held) == 1, "request was not held")
    held[0].continue_()
    pg.wait_for_selector("#notice p.notice-ok")
    pg.unroute("**/stuck-queue/run")

    pg.route("**/stuck-queue/run", lambda r: r.abort())
    pg.locator("form[hx-post$='/stuck-queue/run'] button").click()
    pg.wait_for_selector("#notice p.notice-err")
    check("could not reach" in pg.inner_text("#notice"), "aborted request shows no 'could not reach'")
    pg.unroute("**/stuck-queue/run")

    pg.goto(BASE + "/maintenance", wait_until="load")
    pg.route("**/stuck-queue/results", lambda r: r.abort())
    pg.evaluate(POLL_JS, BASE + "/maintenance/stuck-queue/results")
    pg.wait_for_selector("#notice p.notice-err")
    pg.unroute("**/stuck-queue/results")
    try:
        pg.wait_for_selector("#notice p", state="detached", timeout=5000)
    except PlaywrightTimeout:
        pass
    check(pg.locator("#notice p").count() == 0, "a poll's own error notice stays after the poll recovers")

    maintenance_views(pg)

    pg.goto(BASE + "/maintenance", wait_until="load")
    pg.click("[data-maint-view=settings]")
    pg.click("[data-maint-section=timers]")
    check(pg.url.endswith("#settings-timers"), f"settings section not in the URL: {pg.url}")
    sent = []
    pg.on("request", lambda r: sent.append(r.url) if "incident-timers" in r.url else None)
    save = pg.locator("#incident-timers button[type=submit]")
    reset = pg.locator("#incident-timers [data-reset=stall_minutes]")
    check(not save.is_visible() and not reset.is_visible(), "Save or Reset shown before any change")
    pg.fill("#timer-stall_minutes", "99")
    check(save.is_visible(), "Save bar hidden with a changed field")
    reset.click()
    check(not save.is_visible() and not reset.is_visible(), "Save or Reset still shown after Reset")
    check(pg.input_value("#timer-stall_minutes") == "60", "timers Reset did not restore the default")
    check(not sent, f"timers Reset sent a request: {sent}")
    pg.fill("#timer-stall_minutes", "61")
    held = []
    pg.route("**/incident-timers/settings", lambda r: held.append(r))
    save.click()
    pg.wait_for_timeout(300)
    check(save.is_disabled(), "timers Save not disabled while saving")
    check(reset.is_visible() and not reset.is_disabled(), "timers Reset hidden or disabled by Save")
    check(len(held) == 1, "timers Save request was not held")
    held[0].continue_()
    pg.wait_for_selector("#notice p.notice-ok")
    pg.unroute("**/incident-timers/settings")
    check("Saved" in pg.inner_text("#notice"), "timers Save notice does not say Saved")
    box = pg.locator("#notice").bounding_box()
    check(box and 0 <= box["y"] < 900, "timers Save notice outside the viewport")
    check(pg.locator("#incident-timers").is_visible(), "Save left the timers section")

    pg.click("#pause-toggle button")
    pg.wait_for_selector("#pause-toggle >> text=Resume")
    check("/media/maintenance" in pg.url, f"Pause navigated away: {pg.url}")
    pg.click("#pause-toggle button")
    pg.wait_for_selector("#pause-toggle >> text=Pause agent")
    check("/media/maintenance" in pg.url, f"Resume navigated away: {pg.url}")

    health(pg)
    workbench(pg)

    pg.goto(BASE + "/monitoring/3", wait_until="load")
    pg.route("**/explain", lambda r: r.fulfill(status=500, body="boom"))
    explain = pg.locator("form[hx-post$='/explain'] button[type=submit]")
    armed_click(explain)
    pg.wait_for_selector("#notice p.notice-err")
    check("boom" in pg.inner_text("#notice"), "explain 500 text not shown in #notice")
    check(pg.locator("form[hx-post$='/explain']").count() == 1, "explain card was replaced by the error")
    check("is-armed" not in (explain.get_attribute("class") or ""), "Explain stays armed after it failed")
    pg.unroute("**/explain")

    import_and_grab(br)

    pg.goto(BASE + PAGES["incident-audio"], wait_until="load")
    approves = []
    pg.route("**/approve-escalation", lambda r: (approves.append(r.request.method), r.fulfill(status=204, body="")))
    approve_btn = pg.locator("button", has_text="Approve & Run")
    approve_btn.click()
    pg.wait_for_timeout(200)
    check("is-armed" in (approve_btn.get_attribute("class") or ""), "first click did not arm Audio Approve & Run")
    check(len(approves) == 0, f"arming click sent {len(approves)} approve requests")
    approve_btn.click()
    pg.wait_for_timeout(200)
    check(approves == ["POST"], f"confirm click requests = {approves}, want ['POST']")
    pg.unroute("**/approve-escalation")

    pg.goto(BASE + "/", wait_until="load")
    pg.locator("a", has_text="NOVA S01E01").first.click()
    pg.wait_for_load_state("load")
    pg.locator("button", has_text="Mark resolved").first.click()
    expect_ok(pg, "Marked resolved.")
    check("?done=" not in pg.url, f"?done= left in the URL: {pg.url}")
    check(pg.locator("#notice").count() == 1, "more than one #notice after Resolve")
    check(pg.locator("nav").count() == 1, "more than one tabs nav after Resolve")
    pg.close()


def live_steps(br):
    pg = br.new_page(viewport={"width": 390, "height": 900})
    pg.set_default_timeout(10000)
    pg.goto(BASE + PAGES["transcript-investigating"], wait_until="load")
    steps = pg.locator("#incident-transcript [data-step]")
    before = steps.count()
    check(before >= 3, f"investigating transcript has {before} steps")
    check(pg.locator(".tl-live").count() == 1, "investigating transcript lacks the working indicator")
    check(pg.locator(".tl-new").count() == 0, "steps highlighted on first load")
    pg.evaluate(
        """() => {
          const old = document.getElementById("incident-transcript");
          const next = old.cloneNode(true);
          const last = next.querySelector("[data-step='2']");
          const add = last.cloneNode(true);
          add.dataset.step = "3";
          last.after(add);
          old.replaceWith(next);
        }"""
    )
    pg.wait_for_timeout(200)
    check(steps.count() == before + 1, "swap did not add a step")
    check(pg.locator(".tl-new").count() == 1, "new step not highlighted after swap")
    pg.close()


def open_states(pg, scheme, tag):
    problems = []

    def look(name):
        pg.wait_for_timeout(300)
        problems.extend(layout(pg, f"{name} {scheme} {tag}"))
        pg.screenshot(path=f"{SHOTS}/{name}-{scheme}-{tag}.png")

    pg.goto(BASE + "/maintenance", wait_until="load")
    pg.click("[data-maint-view=settings]")
    pg.fill("#timer-max_grabs", "7")
    look("save-bar")
    pg.click("[data-maint-view=overview]")
    pg.wait_for_selector("#maint-guard", state="visible")
    look("unsaved-confirm")
    pg.click("[data-guard=discard]")
    pg.goto(BASE + "/health", wait_until="load")
    pg.click("summary:has-text('Deep tool check')")
    look("deep-check")
    pg.goto(BASE + "/", wait_until="load")
    pg.click("[data-group=show]")
    look("grouped")
    pg.goto(BASE + PAGES["incident-audio"], wait_until="load")
    pg.locator("button", has_text="Approve & Run").click()
    look("armed-approve")
    return problems


def walk_pages(combo):
    scheme, (tag, width) = combo
    problems = []
    with sync_playwright() as pw:
        br = pw.chromium.launch()
        pg = br.new_page(color_scheme=scheme, viewport={"width": width, "height": 900})
        pg.set_default_timeout(10000)
        errors = []
        pg.on("pageerror", lambda e: errors.append(str(e)))
        pg.on("console", lambda m: m.type == "error" and errors.append(m.text))
        for name, path in PAGES.items():
            where = f"{name} {scheme} {tag}"
            resp = pg.goto(BASE + path, wait_until="load")
            pg.wait_for_timeout(800)
            if resp and resp.status != 200:
                problems.append(f"{where}: HTTP {resp.status}")
            if errors:
                problems.append(f"{where}: console errors {errors}")
                errors.clear()
            text = pg.inner_text("body")
            problems += [f"{where}: missing {want!r}" for want in EXPECT.get(name, []) if want not in text]
            problems += layout(pg, where)
            if name == "incidents":
                rows = pg.locator("a[href*='/incidents/']").count()
                if rows != 6:
                    problems.append(f"{where}: {rows} incident rows, want 6")
        problems += open_states(pg, scheme, tag)
        br.close()
    return problems


def main():
    combos = [(scheme, view) for scheme in SCHEMES for view in VIEWPORTS]
    with ThreadPoolExecutor(len(combos)) as pool:
        problems = [p for found in pool.map(walk_pages, combos) for p in found]
    check(not problems, "layout:\n" + "\n".join(problems))
    with sync_playwright() as pw:
        br = pw.chromium.launch()
        live_steps(br)
        interactions(br)
        br.close()
    print("statuses:", sorted(SEED["statuses"].items()))
    print("walk ok")


if __name__ == "__main__":
    main()
