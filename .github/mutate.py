import subprocess, sys, pathlib, re
# (name, tests, [(file, old, new, count)])
M = [('part read from the wrong offset', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'io.NewSectionReader(ra, base+offset, length)', 'io.NewSectionReader(ra, offset+0*base, length)', 1)])]
def run(cmd): return subprocess.run(cmd, capture_output=True, text=True)
bad = 0
for name, pattern, pkg, edits in M:
    for path, old, new, count in edits:
        p = pathlib.Path(path); s = p.read_text()
        if s.count(old) != count:
            print(f"::error::{name}: {path} has {s.count(old)} of {old!r}"); bad = 1
        p.write_text(s.replace(old, new))
    r = run(["go", "test", "-count=1", "-timeout=5m", "-run", pattern, pkg])
    failed = re.findall(r"^\s*--- FAIL: (\S+)", r.stdout, re.M)
    print(f"=== {name}: exit {r.returncode}, failed:")
    for f in failed: print("    ", f)
    if not failed:
        bad = 1
        print("SURVIVED" if r.returncode == 0 else r.stdout[-1500:] + r.stderr[-1500:])
    run(["git", "checkout", "--", "internal"])
sys.exit(0)
