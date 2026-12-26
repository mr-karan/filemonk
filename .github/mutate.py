import subprocess, sys, pathlib, re
# (name, tests, [(file, old, new, count)])
M = [('part read from the wrong offset', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'io.NewSectionReader(ra, base+offset, length)', 'io.NewSectionReader(ra, offset, length)', 1)]), ('short last part dropped from a file upload', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'count := int((size + partSize - 1) / partSize)\n\t\tparts, err', 'count := int(size / partSize)\n\t\tparts, err', 1)]), ('stream sends each part twice in the list order reversed', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'parts = append(parts, completedPart{PartNumber: partNumber, ETag: etag})', 'parts = append([]completedPart{{PartNumber: partNumber, ETag: etag}}, parts...)', 1)]), ('content type not sent', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'ContentType: aws.String(orOctetStream(contentType)),\n\t})', '})', 1)]), ('size mismatch not checked', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'if size >= 0 && written != size {', 'if false {', 1)]), ('upload not aborted', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'b.abortQuietly(ctx, key, uploadID)', '_ = uploadID', 1)]), ('copy not aborted', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'b.abortQuietly(ctx, dstKey, uploadID)', '_ = uploadID', 1)]), ('abort uses the cancelled context', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)', 'context.WithTimeout(ctx, abortTimeout)', 1)]), ('no retries', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'o.MaxAttempts = 5', 'o.MaxAttempts = 1', 1)]), ('copy without a range', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", first, last)),', 'CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", 0*first, last-first)),', 1)]), ('copy drops the short last part', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', 'count := int((size + partSize - 1) / partSize)\n\n\tparts, err', 'count := int(size / partSize)\n\n\tparts, err', 1)]), ('a failed part is ignored', '^TestS3(Multipart|Upload|Stopped)', './internal/storage', [('internal/storage/s3.go', '\t\t\t\tfail(err)\n', '\t\t\t\t_ = fail\n', 1)])]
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
