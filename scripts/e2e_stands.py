#!/usr/bin/env python3
"""End-to-end test of the stands of scripts/box-stands.sh through the public host (tunnel and edge).
STANDS_DOMAIN, STANDS_DIR, STANDS_BIN as for box-stands.sh. Prints no secrets."""
import json, os, re, sys, time, requests

D = "https://" + os.environ["STANDS_DOMAIN"]
S = os.environ["STANDS_DIR"]
BIN = os.environ["STANDS_BIN"]
results = []

def check(name, ok, detail=""):
    results.append((name, bool(ok), detail))
    print(("PASS " if ok else "FAIL ") + name + (" :: " + detail if detail else ""), flush=True)
    return ok

def new_invite(stand):
    import subprocess
    return subprocess.run([BIN + "/control-plane", "invite", "new", "e2e"], env={"CP_DATA": f"{S}/{stand}/data", "PATH": "/usr/bin:/bin"}, capture_output=True, text=True, check=True).stdout.strip()

def sess(stand):
    s = requests.Session()
    s.headers["User-Agent"] = "bui8-e2e/1.0"
    r = s.get(D + "/__stand/" + stand, allow_redirects=False, timeout=30)
    check(f"{stand}: pick stand", r.status_code == 303)
    return s

def post(s, path, data=None, **kw):
    return s.post(D + path, data=data or {}, headers={"Origin": D}, timeout=kw.pop("timeout", 120), **kw)

def msg_of(r):
    m = re.search(r'class="banner">([^<]*)<', r.text)
    return m.group(1) if m else ""

def dashboard_projects(s):
    r = s.get(D + "/_cp/", timeout=30)
    return r, re.findall(r'action="/_cp/projects/([a-z0-9]+)/publish"', r.text)

def common(stand, s, templates, model, prompt):
    r = s.get(D + "/_cp/", timeout=30)
    check(f"{stand}: dashboard", r.status_code == 200 and "Projects" in r.text, f"HTTP {r.status_code}")
    # buy a plan through the fake checkout: gateway webhook format -> inbox -> ledger
    plan = "plan:start"
    r = post(s, "/_cp/buy", {"item": plan}, allow_redirects=False)
    loc = r.headers.get("Location", "")
    check(f"{stand}: buy plan -> checkout", r.status_code == 303 and "/_cp/fakepay/" in loc, loc)
    r = post(s, loc, {}, allow_redirects=True)
    bal = re.search(r'<h3>Credits</h3><p class="big">(-?\d+)</p>', r.text)
    check(f"{stand}: webhook credited plan", bal and int(bal.group(1)) > 0, f"balance {bal.group(1) if bal else '?'}")
    # create projects from templates
    for t in templates:
        t0 = time.time()
        r = post(s, "/_cp/projects", {"name": f"e2e {t}", "template": t}, timeout=180)
        check(f"{stand}: create project {t}", "created" in msg_of(r), f"{msg_of(r)} ({time.time()-t0:.1f}s)")
    r, ids = dashboard_projects(s)
    m = re.search(r"last wake (\d+) ms", r.text)
    check(f"{stand}: cell running, wake time recorded", m is not None, f"wake {m.group(1) if m else '?'} ms")
    # open the Studio: wake + ticket -> /auth/session -> cell session cookie
    r = s.get(D + "/_cp/open", allow_redirects=True, timeout=120)
    check(f"{stand}: open Studio (ticket sign-in)", r.status_code == 200 and any(c.name == "vibechat_session" for c in s.cookies), f"HTTP {r.status_code}")
    r = s.get(D + "/", timeout=30)
    check(f"{stand}: Studio served through the proxy", r.status_code == 200 and "<script" in r.text, f"HTTP {r.status_code}")
    r = s.get(D + "/runtime/v1/projects", timeout=30)
    projs = r.json().get("projects", []) if r.ok else []
    check(f"{stand}: seam lists projects", len(projs) >= len(templates), f"{len(projs)} projects")
    return projs

def agent_build(stand, s, proj, model, prompt):
    pid = proj["id"]
    base = f"/runtime/v1/projects/{pid}/agent"
    r = s.get(D + base + "/capabilities", timeout=30)
    caps = r.json() if r.ok else {}
    mids = [m["id"] for m in caps.get("models", [])]
    check(f"{stand}: agent capabilities offer {model}", model in mids, f"runtime {caps.get('runtime')} models {mids}")
    r = s.post(D + base + "/sessions", json={}, headers={"Origin": D}, timeout=60)
    sid = r.json()["session"]["id"]
    t0 = time.time()
    # The run is synchronous on the seam; a tunnel may drop a long request, so the request runs in a thread and the
    # session status is polled (as the Studio does with its event stream).
    import threading
    box = {}
    def send():
        try:
            rr = s.post(D + base + f"/sessions/{sid}/messages", json={"text": prompt, "modelId": model}, headers={"Origin": D}, timeout=1200)
            box["r"] = rr
        except Exception as e:
            box["e"] = repr(e)
    th = threading.Thread(target=send, daemon=True)
    th.start()
    status = "?"
    while time.time() - t0 < 1200:
        th.join(5)
        if "r" in box:
            break
        try:
            ls = s.get(D + base + "/sessions", timeout=30).json().get("sessions", [])
            status = next((x["status"] for x in ls if x["id"] == sid), "?")
            if time.time() - t0 > 20 and status in ("idle", "error"):
                break
        except Exception:
            pass
    o = {}
    if "r" in box and box["r"].headers.get("content-type", "").startswith("application/json"):
        o = box["r"].json()
        status = o.get("status", status)
    msgs = s.get(D + base + f"/sessions/{sid}/messages", timeout=30).json().get("messages", [])
    last = next((m for m in reversed(msgs) if m.get("role") == "assistant"), {})
    ok = status == "idle" and (o.get("filesChanged", 1) >= 1)
    check(f"{stand}: Pi run builds the site ({model})", ok, f"status {status} toolCalls {o.get('toolCalls')} filesChanged {o.get('filesChanged')} {time.time()-t0:.0f}s; {('error ' + str(o.get('error'))) if o.get('error') else ''} {str(last.get('content'))[:160] if not ok else ''}"[:400])
    return ok

def publish(stand, s, cp_id, label, expect=""):
    r = post(s, f"/_cp/projects/{cp_id}/publish", {}, timeout=600)
    m = re.search(r"Published at (/p/[a-z0-9-]+/)", msg_of(r))
    if not check(f"{stand}: publish {label}", m, msg_of(r)[:300]):
        return None
    url = D + m.group(1)
    p = requests.get(url, headers={"User-Agent": "bui8-e2e/1.0"}, timeout=30)
    check(f"{stand}: published site serves", p.status_code == 200 and "<html" in p.text.lower(), f"{url} HTTP {p.status_code}")
    if expect:
        js = re.findall(r'src="([^"]+\.js)"', p.text)
        body = "".join(requests.get(D + j if j.startswith("/") else url + j, timeout=30).text for j in js)
        check(f"{stand}: published site has the agent's content", expect.lower() in body.lower(), f"looked for {expect!r}")
    return url

def usage(stand, s):
    r = s.get(D + "/_cp/", timeout=30)
    m = re.search(r"<p>(\d+) model calls</p>", r.text)
    bal = re.search(r'<h3>Credits</h3><p class="big">(-?\d+)</p>', r.text)
    check(f"{stand}: usage metered by the gateway", m and int(m.group(1)) > 0, f"{m.group(1) if m else 0} calls, balance {bal.group(1) if bal else '?'}")

def run_ru():
    st = "ru"
    s = sess(st)
    invite = new_invite("ru")
    email = f"e2e-ru-{int(time.time())}@example.com"
    r = post(s, "/_cp/signup", {"name": "E2E RU", "email": email, "password": "e2e-password-" + str(time.time_ns())[-6:], "invite": "wrong", "consent": "yes"})
    check("ru: sign-up refuses a bad invite", "not valid" in msg_of(r))
    pw = "e2e-pass-" + str(time.time_ns())
    r = post(s, "/_cp/signup", {"name": "E2E RU", "email": email, "password": pw, "invite": invite, "consent": "yes"})
    check("ru: sign-up with invite (pocketbase)", "application" in r.text.lower(), f"HTTP {r.status_code}")
    r = post(s, "/_cp/apply", {"about": "e2e test", "goal": "a landing page"})
    check("ru: questionnaire submitted", "review" in msg_of(r))
    r = post(s, "/_cp/projects", {"name": "x", "template": "svelte"})
    check("ru: pending account cannot create projects", "waiting for review" in msg_of(r))
    import subprocess
    out = subprocess.run([BIN + "/control-plane", "approve", email], env={"CP_DATA": f"{S}/ru/data", "PATH": "/usr/bin:/bin"}, capture_output=True, text=True)
    check("ru: operator approves (manual moderation)", out.returncode == 0, out.stdout.strip() + out.stderr.strip()[:200])
    post(s, "/_cp/logout")
    r = post(s, "/_cp/login", {"email": email, "password": "wrong-password"})
    check("ru: wrong password refused", "Wrong email" in msg_of(r))
    r = post(s, "/_cp/login", {"email": email, "password": pw})
    check("ru: sign-in", "Credits" in r.text)
    projs = common(st, s, ["svelte", "react", "templ"], "cloudru/gigachat-4", "")
    by = {p["name"]: p for p in projs}
    agent_build(st, s, by.get("e2e templ", projs[0]), "cloudru/gigachat-4", "Say hello in one sentence and add a file hello.txt with the text hello.")
    built = agent_build(st, s, by.get("e2e svelte", projs[0]), "yandex/deepseek-v4.1-flash",
        "Turn this starter into a landing page for a Moscow coffee shop called 'Kofe na Ugle': change the hero title and subtitle, and the three features to: specialty coffee, fresh pastries, cozy workspace. Keep the existing components. Edit the files directly.")
    usage(st, s)
    _, ids = dashboard_projects(s)
    r = s.get(D + "/_cp/", timeout=30)
    rows = re.findall(r"<tr><td>([^<]+)</td><td>([a-z]+)</td>.*?action=\"/_cp/projects/([a-z0-9]+)/publish\"", r.text, re.S)
    for name, tmpl, cid in rows:
        if tmpl in ("svelte", "react"):
            publish(st, s, cid, f"{name} ({tmpl})", "Kofe na Ugle" if tmpl == "svelte" else "")
        if tmpl == "templ":
            r2 = post(s, f"/_cp/projects/{cid}/publish", {})
            check("ru: templ publish refused with a reason", "Go templ" in msg_of(r2), msg_of(r2)[:120])
    r = s.get(D + "/_cp/account/export", timeout=30)
    check("ru: data export", r.ok and r.json().get("user", {}).get("email") == email)
    r = post(s, "/_cp/cell/sleep", {})
    r = s.get(D + "/runtime/v1/projects", timeout=30)
    check("ru: sleeping cell is not reachable", r.status_code == 503, f"HTTP {r.status_code}")
    t0 = time.time()
    r = post(s, "/_cp/cell/wake", {}, timeout=120)
    check("ru: wake", "running" in r.text, f"{time.time()-t0:.1f}s round trip")

def run_eu():
    st = "eu"
    s = sess(st)
    invite = new_invite("eu")
    r = s.get(D + "/_cp/oidc/0/start", params={"invite": invite, "consent": "yes"}, allow_redirects=False, timeout=60)
    loc = r.headers.get("Location", "")
    check("eu: OIDC start (DCR registered, PKCE)", r.status_code == 302 and "/__issuer/authorize" in loc and "code_challenge" in loc, loc[:120])
    email = f"e2e-eu-{int(time.time())}@example.com"
    # the test issuer's form posts the email back (any email signs in)
    r = s.get(loc, timeout=30)
    form_action = re.search(r'<form[^>]*action="([^"]*)"', r.text)
    import html as _h
    hidden = {k: _h.unescape(v) for k, v in re.findall(r'<input type="hidden" name="([^"]+)" value="([^"]*)"', r.text)}
    act = form_action.group(1) if form_action else loc
    if act.startswith("/"):
        act = D + "/__issuer" + act if not act.startswith("/__issuer") else D + act
    hidden.update({"email": email, "name": "E2E EU"})
    r = s.post(act, data=hidden, allow_redirects=True, headers={"Origin": D}, timeout=60)
    check("eu: OIDC callback creates the account", "application" in r.text.lower() or "Credits" in r.text, f"HTTP {r.status_code} {r.url[:80]}")
    post(s, "/_cp/apply", {"about": "e2e", "goal": "portfolio"})
    import subprocess
    out = subprocess.run([BIN + "/control-plane", "approve", email], env={"CP_DATA": f"{S}/eu/data", "PATH": "/usr/bin:/bin"}, capture_output=True, text=True)
    check("eu: operator approves", out.returncode == 0, out.stderr.strip()[:200])
    projs = common(st, s, ["svelte", "react", "templ"], "openrouter/gpt-oss-120b", "")
    by = {p["name"]: p for p in projs}
    agent_build(st, s, by.get("e2e templ", projs[0]), "openrouter/gpt-oss-120b", "Say hello in one sentence and add a file hello.txt with the text hello.")
    agent_build(st, s, by.get("e2e react", projs[0]), "xai/grok-4.20",
        "Turn this starter into a portfolio landing page for a Berlin photographer named Lena Vogel: change the hero title and subtitle, and the three features to: weddings, portraits, events. Keep the existing components. Edit the files directly.")
    usage(st, s)
    r = s.get(D + "/_cp/", timeout=30)
    rows = re.findall(r"<tr><td>([^<]+)</td><td>([a-z]+)</td>.*?action=\"/_cp/projects/([a-z0-9]+)/publish\"", r.text, re.S)
    for name, tmpl, cid in rows:
        if tmpl == "react":
            publish(st, s, cid, f"{name} ({tmpl})", "Lena Vogel")

def run_private():
    st = "private"
    s = sess(st)
    r = s.get(D + "/", allow_redirects=False, timeout=30)
    check("private: unauthenticated browser goes to sign-in", r.status_code == 303 and r.headers.get("Location") == "/auth/login", f"HTTP {r.status_code}")
    r = s.post(D + "/auth/login", data={"token": "wrong"}, headers={"Origin": D}, timeout=30)
    check("private: wrong token refused", r.status_code == 401)
    tok = open(f"{S}/private/host-token").read().strip()
    r = s.post(D + "/auth/login", data={"token": tok}, headers={"Origin": D}, timeout=30)
    check("private: token sign-in", r.status_code == 200 and any(c.name == "vibechat_session" for c in s.cookies))
    r = s.get(D + "/", timeout=30)
    check("private: Studio", r.status_code == 200 and "<script" in r.text)
    r = s.post(D + "/runtime/v1/projects", json={"name": "private svelte", "templateId": "svelte"}, headers={"Origin": D}, timeout=180)
    check("private: create project", r.status_code == 201, f"HTTP {r.status_code}")
    if r.status_code == 201:
        agent_build(st, s, r.json()["project"], "xai/grok-4.20",
            "Change the hero title of this site to 'Private VibeChat works' and the subtitle to 'Built by the Pi agent'. Edit the files directly.")

if __name__ == "__main__":
    which = sys.argv[1:] or ["ru", "eu", "private"]
    for w in which:
        try:
            {"ru": run_ru, "eu": run_eu, "private": run_private}[w]()
        except Exception as e:
            check(f"{w}: exception", False, repr(e)[:300])
    print(f"\nSUMMARY: {sum(1 for r in results if r[1])}/{len(results)} passed")
    json.dump(results, open(f"{S}/results-{'-'.join(which)}.json", "w"), indent=1)
