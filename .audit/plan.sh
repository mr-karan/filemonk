mkdir -p .scratch
cat > .scratch/gen.js <<'GEN'
import { compareValues } from '../ui/src/js/table.js';
const words=['report','Report','résumé','file','File','scan','IMG','img','über','Zoë','data','日本','Привет','v','straße','a'];
const seps=['',' ','_','-','.',', ','(',')','&','+',"'",'#','@','~','=','!','[','$','%'];
const exts=['.pdf','.PDF','.tar.gz','','.txt'];
let x=1; const r=n=>(x=(x*48271)%2147483647)%n;
const s=new Set();
while(s.size<4000){let n='';if(r(4)==0)n+=seps[r(seps.length)];n+=words[r(words.length)];for(let i=r(3);i>=0;i--){n+=seps[r(seps.length)];n+=r(2)?String(r(3)==0?r(1000000):r(120)).padStart(r(3)*2,'0'):words[r(words.length)]}s.add(n+exts[r(exts.length)])}
const a=[...s]; const b=a.slice().sort(compareValues);
const rank=[];let k=0;b.forEach((n,i)=>{if(i&&compareValues(b[i-1],n)!==0)k++;rank.push(k)});
await Bun.write('.scratch/order.json',JSON.stringify({b,rank}));
GEN
cat > internal/listing/zz_scratch_test.go <<'GEN'
package listing
import ("testing";"os";"encoding/json";"fmt")
func TestScratch(t *testing.T){
 d,_:=os.ReadFile("../../.scratch/order.json"); var o struct{B []string;Rank []int}; if err:=json.Unmarshal(d,&o);err!=nil{t.Fatal(err)}
 var e []Entry; pos:=map[string]int{}; for i,n:=range o.B{e=append(e,Entry{Name:n});pos[n]=o.Rank[i]}
 for i:=range e{j:=(i*7919)%len(e); e[i],e[j]=e[j],e[i]}
 Sort(e,"name",false); bad:=0
 for i:=1;i<len(e);i++{ if pos[e[i-1].Name]>pos[e[i].Name]{bad++; if bad<40{fmt.Printf("go: %q < %q\n",e[i-1].Name,e[i].Name)}}}
 fmt.Println("inversions",bad,"of",len(e))
}
func BenchmarkSort(b *testing.B){ for b.Loop(){ e:=make([]Entry,20000); for i:=range e{e[i].Name=fmt.Sprintf("scan-%06d.pdf",(i*7919)%20000)}; Sort(e,"name",false)}}
GEN
rows() { psqlx -q -d $1 <<SQL
SET session_replication_role = replica;
INSERT INTO projects(id,name,slug,owner_id) SELECT md5('rows$2')::uuid,'Rows $2','rows$2',id FROM users WHERE email='alex@example.com';
INSERT INTO folders(id,project_id,parent_id,name,path,created_by) VALUES (md5('rowsroot$2')::uuid,md5('rows$2')::uuid,NULL,'','/',md5('u1')::uuid);
INSERT INTO files(id,folder_id,name,size_bytes,mime_type,storage_key,checksum_sha256,uploaded_by,created_at,updated_at,content_created_at)
SELECT md5('rf$2/'||d)::uuid,md5('rowsroot$2')::uuid,'scan-'||lpad(d::text,6,'0')||'.pdf',(random()*5e6)::bigint,'application/pdf','seed/rf$2/'||d,md5('$2'||d)||md5(d||'x'),md5('u1')::uuid,now()-d*interval '1 hour',now()-d*interval '1 hour',now()-d*interval '1 hour' FROM generate_series(1,$2) d;
SQL
}
echo "== unit"
(cd ui && bun test src/js/table.test.js 2>&1 | tail -8) || true
bun .scratch/gen.js
go vet ./internal/web ./internal/handler ./internal/listing ./internal/app || true
go mod tidy -diff || true
go test ./internal/listing -v -bench Sort 2>&1 | tail -40 || true
rm internal/listing/zz_scratch_test.go
psqlx -d postgres -c 'CREATE DATABASE filemonk_test' || true
TEST_DATABASE_URL="$PGURL/filemonk_test?sslmode=disable" go test ./internal/web 2>&1 | tail -40 || true
ls -l /tmp/base /tmp/head

newdb a; for n in 20 200; do rows a $n; done
newdb b; for n in 20 200; do rows b $n; done
serve base a 18010; serve head b 18020
login 18010 alex; login 18020 alex
ROOT=$(psqlx -d a -Atc "SELECT id FROM folders WHERE parent_id IS NULL AND project_id=(SELECT id FROM projects WHERE slug='flat')")
echo "== JSON API unchanged"
for p in /api/v1/projects/flat/folders/$ROOT /api/v1/s/seedflat/contents "/api/v1/s/seedflat/contents?page=2"; do
  curl -s -b /tmp/jar-18010-alex "http://localhost:18010$p" > /tmp/j1; curl -s -b /tmp/jar-18020-alex "http://localhost:18020$p" > /tmp/j2
  cmp /tmp/j1 /tmp/j2 && echo "same $(wc -c < /tmp/j2) $p"; done
echo "== server: status bytes median-of-9 ms"
for p in /p/flat "/p/flat?page=100" "/p/flat?sort=size&dir=desc" "/p/flat?sort=modified" /s/seedflat "/s/seedflat?page=100" /p/rows20 /p/rows200 /p/huge; do
  for i in 1 2 3 4 5 6 7 8 9; do for s in 18010 18020; do
    curl -s -o /dev/null -b /tmp/jar-$s-alex -w "$s %{http_code} %{size_download} %{time_total}\n" "http://localhost:$s$p"; done; done > /tmp/t
  for s in 18010 18020; do echo "$p $s $(grep ^$s /tmp/t | sort -k4 -n | sed -n 5p | cut -d' ' -f2-)"; done
done | tee /tmp/out/server.txt

echo "== e2e on head"
( cd ui && FILEMONK_URL=http://localhost:18020 bunx playwright test e2e/tables.spec.ts -g 'pages a large folder' --reporter=line 2>&1 | tail -40 ) || true

cat > .audit/drop.mjs <<'JS'
// Open a page through a proxy that cuts the first large answer half way, then reload. 20 Mbit/s, desktop.
import net from 'node:net';
import { createRequire } from 'node:module';
const { chromium } = createRequire(process.cwd() + '/package.json')('@playwright/test');
const [port, path, cut] = [Number(process.argv[2]), process.argv[3], Number(process.argv[4])];
let sent = 0, armed = true;
const proxy = net.createServer(c => {
  const s = net.connect(port, '127.0.0.1'); let mine = 0;
  c.on('data', d => s.write(d)); c.on('error', () => s.destroy()); s.on('error', () => c.destroy());
  s.on('data', d => { mine += d.length; sent += d.length; if (armed && mine > cut) { armed = false; c.destroy(); s.destroy(); return; } if (!c.write(d)) { s.pause(); c.once('drain', () => s.resume()); } });
  s.on('end', () => c.end()); c.on('close', () => s.destroy());
}).listen(0, '127.0.0.1');
await new Promise(r => proxy.once('listening', r));
const browser = await chromium.launch(); const page = await (await browser.newContext()).newPage();
page.setDefaultTimeout(300000);
await page.goto(`http://localhost:${port}/login`);
await page.fill('input[name=email]', 'alex@example.com'); await page.fill('input[name=password]', 'devpass123');
await Promise.all([page.waitForURL(u => !u.pathname.startsWith('/login')), page.press('input[name=password]', 'Enter')]);
const cdp = await page.context().newCDPSession(page); await cdp.send('Network.enable');
await cdp.send('Network.emulateNetworkConditions', { offline: false, latency: 20, downloadThroughput: 20e6 / 8, uploadThroughput: 5e6 / 8 });
const url = `http://127.0.0.1:${proxy.address().port}${path}`.replace('127.0.0.1', 'localhost');
const t0 = Date.now(); let first = 'loaded';
await page.goto(url, { waitUntil: 'load' }).catch(e => { first = String(e).split('\n')[0]; });
const t1 = Date.now(); const partial = await page.locator('tbody tr').count().catch(() => -1);
await page.goto(url, { waitUntil: 'load' });
const t2 = Date.now();
console.log(JSON.stringify({ path, port, dropped: !armed, first, partialRows: partial, firstMs: t1 - t0, retryMs: t2 - t1, totalMs: t2 - t0, MB: +(sent / 1e6).toFixed(2), rows: await page.locator('tbody tr').count() }));
await browser.close(); process.exit(0);
JS
cat > .audit/shot.mjs <<'JS'
import { createRequire } from 'node:module';
const { chromium } = createRequire(process.cwd() + '/package.json')('@playwright/test');
const b = await chromium.launch(); const page = await (await b.newContext({ viewport: { width: 1100, height: 420 } })).newPage();
await page.goto('http://localhost:18020/login'); await page.fill('input[name=email]', 'alex@example.com'); await page.fill('input[name=password]', 'devpass123');
await Promise.all([page.waitForURL(u => !u.pathname.startsWith('/login')), page.press('input[name=password]', 'Enter')]);
const shot = async n => console.log('SHOT ' + n + ' ' + (await page.screenshot({ type: 'jpeg', quality: 60 })).toString('base64'));
await page.goto('http://localhost:18020/p/flat?sort=size&dir=desc'); await page.getByRole('checkbox', { name: 'Select all on this page' }).check(); await shot('top');
await page.goto('http://localhost:18020/p/flat?page=2'); await page.locator('.pagination').scrollIntoViewIfNeeded(); await shot('bottom');
await page.setViewportSize({ width: 390, height: 700 }); await page.goto('http://localhost:18020/s/seedflat'); await page.locator('.pagination').scrollIntoViewIfNeeded(); await shot('phone');
await b.close();
JS
echo "== shots"; ( cd ui && bun ../.audit/shot.mjs ) || true

echo "== dropped connection"
( cd ui && for i in 1 2 3; do bun ../.audit/drop.mjs 18020 /p/flat 480000; bun ../.audit/drop.mjs 18020 /s/seedflat 100000; done
  bun ../.audit/drop.mjs 18010 /s/seedflat 9600000; bun ../.audit/drop.mjs 18010 /p/flat 49000000 ) 2>&1 | tee /tmp/out/drop.txt || true

echo "== browser"
cd ui
for i in 1; do for s in 18020 18010; do echo "server $s"; FM_URL=http://localhost:$s bun ../.audit/browser.mjs /p/rows20 /p/rows200 /p/huge; done; done | tee /tmp/out/browser-small.txt
FM_URL=http://localhost:18020 bun ../.audit/browser.mjs /p/flat /s/seedflat | tee /tmp/out/browser-head.txt
FM_URL=http://localhost:18010 RUNS=1 bun ../.audit/browser.mjs /s/seedflat /p/flat | tee /tmp/out/browser-base.txt
cd ..
