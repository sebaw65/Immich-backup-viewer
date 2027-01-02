"""Runs the real program beside a small backup on Linux or macOS: API, browser window, clean exit, backup unchanged."""
import glob, gzip, hashlib, json, os, shutil, signal, struct, subprocess, sys, tempfile, time, urllib.request, zlib

program = os.path.abspath(sys.argv[1])
mac = sys.platform == "darwin"
disk = os.path.realpath(os.path.join(tempfile.mkdtemp(), "")) + "/photo backup ąęł"
media, uid = disk + "/immich-app/library", "11111111-1111-4111-8111-111111111111"


def check(ok, what):
    if not ok:
        sys.exit("FAILED: " + what)
    print("ok:", what, flush=True)


def wait(seconds, ready):
    end = time.time() + seconds
    while time.time() < end:
        if x := ready():
            return x
        time.sleep(0.5)


def png(shade):
    chunk = lambda kind, b: struct.pack(">I", len(b)) + kind + b + struct.pack(">I", zlib.crc32(kind + b))
    rows = (b"\0" + bytes([shade, 120, 200]) * 800) * 600
    return b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", 800, 600, 8, 2, 0, 0, 0)) + chunk(b"IDAT", zlib.compress(rows)) + chunk(b"IEND", b"")


def snapshot():
    files = sorted(f for f in glob.glob(disk + "/immich-app/**", recursive=True) if os.path.isfile(f))
    return [(f, os.stat(f).st_mtime_ns, hashlib.sha256(open(f, "rb").read()).hexdigest()) for f in files]


asset = "aaaaaaaa-0000-4000-8000-%012d"
for d in (f"upload/{uid}", "library/admin", "backups", "thumbs"):
    os.makedirs(f"{media}/{d}")
rows = []
for n in range(1, 21):
    with open(f"{media}/upload/{uid}/{asset % n}.png", "wb") as f:
        f.write(png(n * 10))
    t = f"2026-11-{n:02} 10:00:00+00"
    rows.append(f"{asset % n}\t{uid}\tIMAGE\t/data/upload/{uid}/{asset % n}.png\tzdjęcie {n}.png\t{t}\t{t}\ttimeline\t800\t600\tactive")
sql = ['COPY public."user" (id, email, name, "createdAt") FROM stdin;', f"{uid}\ta@example.com\tTester\t2023-01-01 00:00:00+00", "\\.",
       'COPY public.asset (id, "ownerId", type, "originalPath", "originalFileName", "fileCreatedAt", "localDateTime", visibility, width, height, status) FROM stdin;',
       *rows, "\\.", 'COPY public.asset_file ("assetId", type, path) FROM stdin;', "\\.", ""]
with gzip.open(media + "/backups/immich-db-backup-20261201T020000-v4.0.1-pg18.sql.gz", "wb") as f:
    f.write("\n".join(sql).encode())
shutil.copy2(program, disk)
before, run_file, log = snapshot(), disk + "/BackupViewer-data/running.json", disk + "/BackupViewer-data/log.txt"


def read_run():
    try:
        return json.load(open(run_file))
    except (OSError, ValueError):
        return None


def get(run, path):
    return urllib.request.urlopen(urllib.request.Request(run["URL"] + path, headers={"X-Viewer-Key": run["Key"]}), timeout=30).read()


def start(*args):
    return subprocess.Popen([disk + "/BackupViewer", *args], cwd="/")


p = start("-no-window")
try:
    run = wait(30, read_run)
    check(run, "server started")
    status = wait(30, lambda: (s := json.loads(get(run, "/_viewer/status")))["state"] != "loading" and s)
    print(status)
    check(status and status["state"] == "ready", "backup found and loaded")
    check(status["media"] == media, "media folder")
    check(len(get(run, f"/api/assets/{asset % 1}/thumbnail?size=thumbnail")) > 300, "generated thumbnail")
    p.send_signal(signal.SIGTERM)
    check(p.wait(15) == 0 and not os.path.exists(run_file), "stops cleanly")

    browser = "Safari" if mac else "chrome"
    p = start()
    check(wait(30, read_run), "started with a window")
    # a cold Safari needs 10 s or more to load the page; closed before that, it never was a window for the program
    check(wait(120, lambda: "window opened" in open(log, encoding="utf-8").read()), "page opened")
    time.sleep(15)
    check(p.poll() is None, "still running while the window is open")
    subprocess.run(["pkill", "-x", browser] if mac else ["pkill", "-f", "user-data-dir=/tmp/smoke-browser"], check=True)
    check(p.wait(40) == 0, "ends after its window")
    check(snapshot() == before, "backup unchanged")
finally:
    if p.poll() is None:
        p.kill()
    if os.path.exists(log):
        print(open(log).read())
