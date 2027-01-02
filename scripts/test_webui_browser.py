"""Browser gates for the real Workbench with isolated storage and deterministic worker fixtures."""

import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time

import pytest
from cryptography import x509
from cryptography.hazmat.primitives.serialization import Encoding

from gen_topology import compute_lfdi, compute_sfdi
from test_egot_sim_live import _free_tcp_port, generate_ephemeral_pki, wait_for_port

ROOT = Path(__file__).resolve().parents[1]
pytestmark = pytest.mark.skipif(
    importlib.util.find_spec("pytest_playwright") is None, reason="install the uv browser group"
)

# Only the worker boundary is stubbed. Schema discovery and Explorer evaluations
# use the repository's Python code. No public S3, real DERs or user PKI needed.
WORKER = """
import json, os, sys, time
def arg(name):
    return sys.argv[sys.argv.index(name)+1]
script = sys.argv[3]
if script.endswith("explore_service.py"):
    os.execv(sys.executable, [sys.executable, os.environ["EXPLORER_SCRIPT"], *sys.argv[4:]])
elif script.endswith("egot_sim.py"):
    mode = arg("--scenario")
    time.sleep(30 if mode=="reserve" else 0.65)
    sys.exit(1 if mode=="eim" else 0)
elif script == "-c":
    large = sys.argv[5].endswith("large.dss")
    buses = [dict(id=str(i) if large else "671", has_coord=True, x=i%100, y=i//100, kv_base=2.4)
             for i in range(10000 if large else 1)]
    branches = [{"from": str((i-1)//2), "to": str(i), "kind":"line"} for i in range(1,len(buses))]
    print(json.dumps(dict(buses=buses, branches=branches)))
elif script.endswith("preview_house_profile.py"):
    hid = arg("--house-id")
    with open(arg("--topology")) as f:
        profile = json.load(f)["houses"][hid]["dhw_profile"]
    print(json.dumps(dict(house_id=hid, bus="671", steps=2, step_seconds=300, dhw_profile=profile,
          summary=dict(mean_mains_temp_f=0), orig_kw=[2,3], disagg_base_kw=[1,2], hot_volume_gal=[1,2])))
"""


def write_fixtures(root):
    for folder in ("scripts", "config", "data/topologies", "ssl", "model"):
        (root / folder).mkdir(parents=True)
    for script in ("egot_sim", "explore_service", "preview_house_profile", "analyze_privacy"):
        (root / f"scripts/{script}.py").touch()
    (root / "uv-stub").write_text(f"#!{sys.executable}\n" + WORKER)
    (root / "uv-stub").chmod(0o755)
    shutil.copy(ROOT / "model/IEEE13Nodeckt.dss", root / "model")
    (root / "model/large.dss").touch()
    generate_ephemeral_pki(str(root / "ssl"), 1)
    cert = x509.load_pem_x509_certificate((root / "ssl/client-0001.crt").read_bytes())
    lfdi = compute_lfdi(cert.public_bytes(Encoding.DER))
    der = dict(
        cert="ssl/client-0001.crt",
        key="ssl/client-0001.key",
        lfdi=lfdi,
        sfdi=compute_sfdi(lfdi),
        bus="671.1",
        phases=1,
        kv=2.4,
        rated_kw=5,
        der_type="pv",
        house_id="home",
    )
    house = dict(bus="671", load_name="load", dhw_profile=dict(enabled=True, seed=42))
    doc = dict(feeder="IEEE13Nodeckt", houses={"home": house}, ders={"der1": der})
    (root / "config/der_topology.json").write_text(json.dumps(doc))
    (root / "data/topologies/bad.json").write_text("{")
    # Display-only inventory. Distinct paths exercise the cost of missing certificates.
    fleet = {
        f"der{i:05d}": dict(
            cert=f"ssl/test{i}.crt",
            key=f"ssl/test{i}.key",
            bus=str(i),
            house_id=f"home{i}",
            rated_kw=3,
            phases=1,
            der_type="pv",
        )
        for i in range(10000)
    }
    (root / "data/topologies/large.json").write_text(json.dumps(dict(feeder="large", ders=fleet)))


@pytest.fixture(scope="module")
def workbench(tmp_path_factory):
    root = tmp_path_factory.mktemp("workbench")
    write_fixtures(root)
    binary = root / "egot-server"
    subprocess.run(["go", "build", "-o", binary, "./cmd/egot-server"], cwd=ROOT, check=True)
    ui, tls = _free_tcp_port(), _free_tcp_port()
    while tls == ui:
        tls = _free_tcp_port()
    env = dict(
        os.environ,
        EGOT_UV_BIN=str(root / "uv-stub"),
        EGOT_CLIENT_BIN="/bin/true",
        EXPLORER_SCRIPT=str(ROOT / "scripts/explore_service.py"),
    )
    log = root / "server.log"
    with log.open("w") as output:
        proc = subprocess.Popen(
            [
                binary,
                "-addr",
                f"127.0.0.1:{tls}",
                "-ui-addr",
                f"127.0.0.1:{ui}",
                "-db",
                "test.db",
                "-ssl",
                "ssl",
            ],
            cwd=root,
            env=env,
            stdout=output,
            stderr=subprocess.STDOUT,
        )
        try:
            wait_for_port("127.0.0.1", ui)
            yield f"http://127.0.0.1:{ui}/ui", proc.pid
        finally:
            proc.terminate()
            try:
                proc.wait(10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
            if proc.returncode:
                print(log.read_text()[-2000:])


@pytest.fixture(scope="module")
def chromium_browser(playwright):
    exe = shutil.which("chromium") or shutil.which("chromium-browser") or playwright.chromium.executable_path
    if not Path(exe).exists():
        pytest.skip("Chromium unavailable")
    browser = playwright.chromium.launch(executable_path=exe, args=["--disable-dev-shm-usage"])
    yield browser
    browser.close()


@pytest.fixture
def tab(chromium_browser):
    page = chromium_browser.new_page(viewport={"width": 1450, "height": 960})
    page.set_default_timeout(8000)
    errors = []
    page.on("pageerror", lambda err: errors.append(str(err)))
    yield page
    page.close()
    assert not errors


@pytest.mark.parametrize(
    "scenario,terminal", [("baseline", "completed"), ("eim", "failed"), ("reserve", "terminated")]
)
def test_run_terminal_without_reload(tab, workbench, scenario, terminal):
    url, _ = workbench
    tab.goto(url + "/scenarios")
    navigations = []
    tab.on("framenavigated", lambda frame: navigations.append(frame.url))
    tab.select_option("#run-scenario", scenario)
    tab.uncheck("#run-reset-db")
    tab.click("#btn-start-run")
    badge = tab.locator("#live-status-badge")
    tab.wait_for_function("() => document.querySelector('#live-status-badge').textContent === 'running'")
    if scenario == "reserve":
        tab.click("#btn-stop-run")
    tab.wait_for_function("s => document.querySelector('#live-status-badge').textContent === s", arg=terminal)
    assert badge.inner_text().lower() == terminal
    tab.reload()
    tab.wait_for_timeout(850)
    assert navigations == [url + "/scenarios"]


def hold_first_response(tab, path):
    # Simulate a response which has already crossed the network when aborted.
    tab.add_init_script(
        """{
        const original = window.fetch;
        let first = true;
        window.fetch = async (url, options) => {
            if (!first || !String(url).includes(PATH)) return original(url, options);
            first = false;
            window.firstSignal = options.signal;
            const result = await original(url, options);
            await new Promise(resolve => window.releaseFirst = resolve);
            return result;
        };
    }""".replace("PATH", json.dumps(path))
    )


def test_explorer_generation_and_validation(tab, workbench):
    url, _ = workbench
    hold_first_response(tab, "/api/explorer/run")
    tab.goto(url + "/explorer")
    tab.wait_for_function("() => !!window.releaseFirst", timeout=30000)
    tab.select_option("#exp-feeder-dss", "synthetic")
    tab.select_option("#exp-steps", "48")
    tab.click('[data-algo-id="reserve"]')
    tab.wait_for_function(
        "() => document.querySelector('#exp-status').textContent.includes('synthetic')", timeout=20000
    )
    assert tab.evaluate("firstSignal.aborted")
    current = tab.inner_text("#exp-status")
    tab.evaluate("releaseFirst()")
    tab.wait_for_timeout(200)
    assert tab.inner_text("#exp-status") == current
    field = tab.locator(".exp-num-input").first
    minimum, step = field.evaluate("e => [+e.min,+e.step]")
    field.fill(str(minimum + 1.7 * step))
    field.blur()
    assert float(field.input_value()) == pytest.approx(minimum + 2 * step)
    tab.select_option("#exp-fleet-config", "data/topologies/bad.json")
    tab.click("#btn-exp-run")
    tab.locator("#exp-status").filter(has_text="Evaluation failed").wait_for()


def test_inventory_scale(tab, workbench):
    url, pid = workbench
    query = "?topology=data/topologies/large.json&dss=model/large.dss"
    start = time.monotonic()
    inventory = tab.goto(url + "/ders" + query).body()
    assert tab.locator("#ders-fleet-table tbody tr").count() == 50
    assert b"der09999" not in inventory and len(inventory) < 400_000
    tab.goto(url + "/ders" + query + "&der_q=der09999")
    assert tab.locator("#ders-fleet-table tbody tr").count() == 1
    graph = tab.goto(url + "/feeders" + query).body()
    assert b"der09999" not in graph and len(graph) < 3_000_000
    tab.fill("#canvas-bus-search", "9999")
    tab.click("#btn-canvas-find")
    tab.locator(".bus-der-card").filter(has_text="der09999").wait_for()
    status = Path(f"/proc/{pid}/status")
    rss = (
        [s for s in status.read_text().splitlines() if s.startswith(("VmRSS:", "VmHWM:"))]
        if status.exists()
        else []
    )
    print(
        f"G10 10k inventory={len(inventory)} B graph={len(graph)} B elapsed={time.monotonic() - start:.2f}s server {rss}"
    )


def test_preview_seed_sync(tab, workbench):
    url, _ = workbench
    hold_first_response(tab, "profile-preview")
    tab.goto(url + "/ders")
    tab.click("#btn-preview-house")
    tab.wait_for_function("() => !!window.releaseFirst")
    tab.click("#btn-new-seed-house")
    tab.wait_for_function("() => document.querySelector('#house-seed-input').value !== '42'")
    seed = tab.input_value("#house-seed-input")
    tab.evaluate("releaseFirst()")
    tab.wait_for_timeout(200)
    assert tab.input_value("#house-seed-input") == seed
    assert seed in tab.inner_text("#house-profile-preview-box")
    assert "Mains: 0.0 °F" in tab.inner_text("#house-profile-preview-box")


def test_smartds_errors_and_poll_termination(tab, workbench):
    url, _ = workbench
    tab.route(
        "**/ui/partials/smartds/browse**",
        lambda r: r.fulfill(
            content_type="text/html",
            body="""
      <form hx-post="/ui/api/smartds/download" hx-target="#smartds-jobs-box">
      <input type="hidden" name="prefix" value="../invalid"><button id="bad-prefix">Test</button></form>""",
        ),
    )
    tab.goto(url + "/feeders")
    tab.click("#btn-browse-smartds-root")
    tab.click("#bad-prefix")
    tab.locator("#smartds-jobs-box [role=alert]").wait_for()
    assert "Retry" in tab.inner_text("#smartds-jobs-box")
    with tab.expect_response("**/ui/api/smartds/download") as response:
        tab.get_by_role("button", name="Retry", exact=True).click()
    assert response.value.status == 400
    assert "traversal" in tab.inner_text("#smartds-jobs-box").lower()
    polls = []
    tab.on("request", lambda req: polls.append(req.url) if "/smartds/jobs" in req.url else None)
    # One active fragment polls the real server, which returns a terminal fragment.
    tab.route(
        "**/ui/partials/smartds/jobs",
        lambda r: r.fulfill(
            content_type="text/html",
            body="""
        <div hx-get="/ui/partials/smartds/jobs" hx-trigger="load delay:100ms" hx-swap="outerHTML">active</div>
    """,
        ),
        times=1,
    )
    tab.evaluate("""() => htmx.ajax('GET','/ui/partials/smartds/jobs',{target:'#smartds-jobs-box'})""")
    tab.locator("#smartds-jobs-inner").wait_for(state="attached")
    tab.wait_for_timeout(1800)
    assert len(polls) == 2


def test_canvas_gestures(tab, workbench):
    url, _ = workbench
    tab.goto(url + "/feeders")
    canvas = tab.locator("#feeder-topology-canvas")
    canvas.scroll_into_view_if_needed()
    rect = canvas.bounding_box()
    x, y = rect["x"] + rect["width"] / 2, rect["y"] + rect["height"] / 2
    tab.mouse.move(x, y)
    tab.mouse.down()
    tab.mouse.move(x + 6, y, steps=6)
    tab.mouse.up()
    assert not tab.is_visible("#bus-inspector-details")
    tab.mouse.click(x + 6, y)
    tab.locator("#bus-inspector-details").wait_for()
    for delta, expected in ((-1, 64), (1, 0.25)):
        zoom = canvas.evaluate(
            """(c,deltaY) => {
          const r = c.getBoundingClientRect();
          for(let i=0;i<150;i++) c.dispatchEvent(new WheelEvent('wheel',
            {deltaY,clientX:r.x+r.width/2,clientY:r.y+r.height/2}));
          return new Promise(resolve => requestAnimationFrame(() => resolve(+c.dataset.zoom)));
        }""",
            delta,
        )
        assert zoom == pytest.approx(expected)


def test_chart_gaps_and_resize(tab, workbench):
    url, _ = workbench
    tab.goto(url + "/ders")
    paths = tab.evaluate("""() => {
        const box = document.createElement("div"), c = document.createElement("canvas");
        c.id = "test-plot";
        box.style.cssText = "width:440px;height:220px";
        document.body.append(box);
        box.append(c);
        const ctx = c.getContext("2d"), ops = [];
        for (const op of ["moveTo","lineTo"]) {
            const original = ctx[op].bind(ctx);
            ctx[op] = (...args) => {
                if (ctx.strokeStyle === "#aa00ff") ops.push(op);
                original(...args);
            };
        }
        EGoTCharts.drawLineChart(c.id, {labels:[1,2,3,4,5],
            series:[{name:"power",color:"#aa00ff",values:[1,2,null,0,3]}]});
        box.style.width = "600px";
        return ops;
    }""")
    assert paths == ["moveTo", "lineTo", "moveTo", "lineTo"]
    tab.wait_for_function("() => document.querySelector('#test-plot').width === 600 * devicePixelRatio")
