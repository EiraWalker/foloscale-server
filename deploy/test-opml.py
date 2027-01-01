"""Run baseline/candidate OPML timing and browser acceptance against an isolated PostgreSQL fixture.

Usage: python deploy/test-opml.py --database-url <fixture DSN> --baseline <exe>
  --candidate <exe> [--web <built web directory> --evidence <directory>]
The DSN names a disposable cluster with CREATE DATABASE permission. Browser mode
uses a locally installed Python Playwright Chromium and takes screenshots.
"""
import argparse
import contextlib
import http.cookiejar
import http.server
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import threading
import time
from urllib.parse import urlsplit, urlunsplit
from urllib.request import (
    HTTPCookieProcessor, ProxyHandler, Request, build_opener,
)
from xml.sax.saxutils import quoteattr

DB_HOSTS = {"127.0.0.1", "localhost"}

def port():
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        return probe.getsockname()[1]

def fixture(w, index):
    if index % 11 == 0:
        time.sleep(3.45)
    elif index % 11 == 1:
        time.sleep(0.13)
        w.send_error(503)
        return
    elif index % 3 == 0:
        time.sleep(0.43)
    else:
        time.sleep(0.08)
    body = (f'<rss version="2.0"><channel><title>Feed {index}</title>'
            f'<link>http://{w.headers["Host"]}/fixture/{index}</link><description>Fixture</description>'
            f'<item><title>Entry {index}</title><guid>item-{index}</guid>'
            f'<link>https://example.test/{index}</link></item></channel></rss>').encode()
    w.send_response(200)
    w.send_header("Content-Type", "application/rss+xml")
    w.send_header("Content-Length", str(len(body)))
    w.end_headers()
    w.wfile.write(body)

class Fixture(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        try:
            if self.path.startswith("/feed/"):
                fixture(self, int(self.path.split("/")[-1]))
            else:
                self.send_error(404)
        except OSError:
            pass
    def log_message(self, *args):
        pass

@contextlib.contextmanager
def mock_sources():
    with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Fixture) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        paths = [f"http://{host}:{server.server_port}/feed/" for host in ("127.0.0.1", "localhost")]
        try:
            yield paths
        finally:
            server.shutdown()
            thread.join()

def opml(paths):
    entries = [f"<outline title=\"Feed {i}\" xmlUrl={quoteattr(paths[i % 2] + str(i))}/>" for i in range(44)]
    return ('<opml version="2.0"><body><outline title="Benchmark">'
            + "".join(entries) + "</outline></body></opml>").encode()

@contextlib.contextmanager
def application(executable, dsn, paths, web):
    parsed = urlsplit(dsn)
    if parsed.hostname not in DB_HOSTS or parsed.port in (None, 5432):
        raise ValueError("Use a separate loopback PostgreSQL fixture port")
    db_name = "opml_accept_" + secrets.token_hex(5)
    # Create/drop only the dedicated fixture database selected by this run.
    psql = os.environ.get("OPML_FIXTURE_PSQL")
    if psql:
        base = [psql, dsn, "-X", "-v", "ON_ERROR_STOP=1", "-c"]
    else:
        if parsed.port != 55439:
            raise ValueError("Set OPML_FIXTURE_PSQL for a different fixture")
        base = ["wsl", "-d", "DesignTools", "-u", "root", "--exec", "docker",
                "exec", "foloscale-opml-dev-pg", "psql", "-U", "postgres", "-X", "-v", "ON_ERROR_STOP=1", "-c"]
    def sql(command):
        subprocess.run(base + [command], stdout=subprocess.DEVNULL,
                       stderr=subprocess.DEVNULL, timeout=90, check=True)
    sql(f"CREATE DATABASE {db_name}")
    address = f"127.0.0.1:{port()}"
    origin = "http://" + address
    settings = {k:v for k,v in os.environ.items()
                if k.lower() not in {"http_proxy","https_proxy","all_proxy","no_proxy"}
                and not k.startswith(("FOLO_","DATABASE_","MINIFLUX_"))}
    password = secrets.token_hex(20)
    settings.update(
        LISTEN_ADDR=address, BASE_URL=origin,
        DATABASE_URL=urlunsplit(parsed._replace(path="/" + db_name)),
        RUN_MIGRATIONS="1", CREATE_ADMIN="1", ADMIN_USERNAME="opml-fixture",
        ADMIN_PASSWORD=password, FOLO_ENABLED="1", FOLO_API_HOSTS=address, FOLO_WEB_HOSTS=address,
        FOLO_WEB_DIR=str(web or ""), FOLO_TRUSTED_FEED_BASES=",".join(paths),
        FETCHER_ALLOW_PRIVATE_NETWORKS="0", FOLO_FETCH_ATTEMPT_SECONDS="3",
        HTTP_CLIENT_TIMEOUT="3", POLLING_FREQUENCY="9999",
    )
    if web:
        settings["FOLO_WEB_DIR"] = str(web.resolve())
    proc = None
    try:
        proc = subprocess.Popen([str(executable.resolve())], env=settings,
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        opener = build_opener(ProxyHandler({}), HTTPCookieProcessor(http.cookiejar.CookieJar()))
        for _ in range(120):
            if proc.poll() is not None:
                raise RuntimeError("Fixture app exited")
            try:
                with opener.open(origin + "/folo/healthz", timeout=1) as response:
                    if response.status == 200:
                        break
            except OSError:
                time.sleep(0.2)
        else:
            raise RuntimeError("Fixture app health timed out")
        yield origin, {"email": "opml-fixture", "password": password}, opener
    finally:
        if proc and proc.poll() is None:
            proc.terminate()
            proc.wait(timeout=12)
        sql(f"DROP DATABASE {db_name} WITH (FORCE)")

def call(http, origin, path, method="GET", data=None, kind="application/json"):
    if isinstance(data, dict):
        data = json.dumps(data).encode()
    req = Request(origin + path, data, method=method, headers={"Content-Type": kind, "Origin": origin})
    with http.open(req, timeout=110) as response:
        return json.load(response)

def form(data, key=False):
    boundary = secrets.token_hex(12)
    body = (f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="mixed-44.opml"\r\n'
            'Content-Type: application/xml\r\n\r\n').encode() + data + b"\r\n"
    if key:
        body += (f'--{boundary}\r\nContent-Disposition: form-data; name="requestId"\r\n\r\n'
                 f'{secrets.token_hex(16)}\r\n').encode()
    return body + f"--{boundary}--\r\n".encode(), f"multipart/form-data; boundary={boundary}"

def time_import(app, dsn, paths, async_mode):
    with application(app, dsn, paths, None) as (origin, credentials, http):
        call(http, origin, "/better-auth/sign-in/email", "POST", credentials)
        body, kind = form(opml(paths), async_mode)
        start = time.perf_counter()
        url = "/subscriptions/import" + ("/jobs" if async_mode else "")
        response = call(http, origin, url, "POST", body, kind)["data"]
        request_time = time.perf_counter() - start
        if async_mode:
            last = 0
            while True:
                job = call(http, origin, f"/subscriptions/import/jobs/{response['jobId']}")["data"]
                assert last <= job["processed"] <= job["total"] == 44
                last = job["processed"]
                if job["finished"]:
                    counts = job["counts"]
                    break
                if time.perf_counter() - start > 110:
                    raise RuntimeError("Import did not finish")
                time.sleep(0.08)
        else:
            counts = {state: len(response[key]) for state, key in [
                ("succeeded", "successfulItems"), ("existing", "conflictItems"), ("failed", "parsedErrorItems")
            ]}
        result = {"request_seconds": round(request_time, 3),
                  "total_seconds": round(time.perf_counter() - start, 3), "counts": counts}
        assert counts["succeeded"] == 36 and counts["failed"] == 8, result
        return result

def browser_run(app, dsn, paths, web, evidence):
    from playwright.sync_api import sync_playwright, expect

    with application(app, dsn, paths, web) as (origin, credentials, _), sync_playwright() as pw:
        with pw.chromium.launch(headless=True) as browser:
            ctx = browser.new_context(viewport={"width":1280,"height":950}, locale="en-US", service_workers="block")
            ctx.route("**/*", lambda r: r.continue_() if r.request.url.startswith(origin + "/") else r.abort())
            page = ctx.new_page()
            page.goto(origin + "/", wait_until="domcontentloaded")
            if page.get_by_label("Self-hosted server URL").count():
                page.get_by_label("Self-hosted server URL").fill(origin)
                page.get_by_role("button", name="Check and save").click()
                page.wait_for_url("**/timeline/**")
            login=ctx.request.post(origin+"/better-auth/sign-in/email", data=credentials,
                                   headers={"Origin":origin})
            assert login.ok
            def open_import():
                page.goto(origin + "/discover", wait_until="domcontentloaded")
                page.get_by_text("Import OPML", exact=True).first.click(timeout=15000)
            open_import()
            modal = page.get_by_role("dialog").filter(visible=True).last
            modal.locator("input[type=file]").set_input_files({
                "name": "mixed-44.opml", "mimeType": "application/xml", "buffer": opml(paths)
            })
            modal.get_by_role("button", name="Import", exact=True).click()
            page.get_by_role("button", name="Import (44)", exact=True).click()
            progress=page.get_by_test_id("opml-job-progress-text")
            expect(progress).to_be_visible(timeout=15000)
            expect(progress).not_to_contain_text("0 / 44 processed", timeout=6000)
            text = progress.inner_text()
            page.screenshot(path=str(evidence/"import-progress.png"))
            assert "44 / 44" not in text, "screenshot should capture real partial progress"
            open_import()
            page.get_by_test_id("opml-resume").click(timeout=12000)
            expect(progress).to_contain_text("44 / 44 processed (100%)",timeout=45000)
            expect(page.get_by_test_id("opml-job")).to_contain_text("36 imported · 0 existing · 8 failed")
            expect(page.get_by_test_id("opml-job")).to_contain_text("Feed server unavailable")
            page.screenshot(path=str(evidence/"import-complete.png"))
            return {"partial":text,"complete":progress.inner_text(),"reopened":True}

def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--database-url", required=True)
    parser.add_argument("--baseline", required=True, type=Path)
    parser.add_argument("--candidate", required=True, type=Path)
    parser.add_argument("--web", type=Path)
    parser.add_argument("--evidence", type=Path, default=Path("opml-evidence"))
    args = parser.parse_args()
    args.evidence.mkdir(exist_ok=True)
    with mock_sources() as paths:
        results = {}
        results["baseline"] = time_import(args.baseline, args.database_url, paths, False)
        print(json.dumps({"baseline":results["baseline"]}), flush=True)
        results["candidate"] = time_import(args.candidate, args.database_url, paths, True)
        print(json.dumps({"candidate":results["candidate"]}), flush=True)
        (args.evidence/"timings.json").write_text(json.dumps(results, indent=2), encoding="utf-8")
        if args.web:
            results["browser"] = browser_run(args.candidate, args.database_url, paths, args.web, args.evidence)
            print(json.dumps(results), flush=True)
            (args.evidence/"timings.json").write_text(json.dumps(results, indent=2), encoding="utf-8")

if __name__ == "__main__":
    main()
