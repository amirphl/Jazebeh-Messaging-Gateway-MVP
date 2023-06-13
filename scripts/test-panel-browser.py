"""Browser smoke test with synthetic data. Set CHROME to a local Chromium executable."""
from itertools import product
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

assets = Path(__file__).resolve().parents[1] / "web/console"
browser = os.environ.get("CHROME") or shutil.which("chromium") or "google-chrome"
fixture = r"""
<script>
window.confirm = () => true
window.fetch = async (path,options) => {
 const data=JSON.parse(options.body)
 window.calls.push({path,data})
 if(data.Query==='fail-once')return {ok:false,status:503,json:async()=>({code:'UNAVAILABLE',request_id:'fixture'})}
 let out={items:[{id:data.Cursor?'second-page-row':'sample',name:'<strong>Safe</strong>'}],next:'next'}
 if(path.endsWith('/customers'))out={items:[{id:data.Cursor?'second':'first',name:'Customer'}],next:data.Cursor?'':'more'}
 if(path.endsWith('start'))out={csrf:'a',captcha:'captcha'}
 if(path.endsWith('login'))out={csrf:'b'}
 if(path.endsWith('verify'))out={csrf:'c',username:'tester',permissions:['customers.read','keys.read','providers.read'],actions:{'customer-enable':'customers','key-issue':'keys','provider-key-reactivate':'providers'},scopes:['senders:read'],idle:4}
 if(path.endsWith('customer-enable'))out=data.Prepare?{intent:'bulk-review'}:{succeeded:data.IDs.length,failed:0}
 if(path.endsWith('key-issue')){
   if(data.Prepare) out={intent:'one-time'}
   else {
     await new Promise(resolve=>setTimeout(resolve,80))
     out={api_key:'test-only'}
   }
 }
 return {ok:true,json:async()=>out}
}
window.calls=[]
window.addEventListener('load',async()=>{
 const check=(v,name)=>{if(!v)throw Error(name)}
 const wait=ms=>new Promise(r=>setTimeout(r,ms))
 const q=s=>document.querySelector(s)
 try{
   await wait(100)
   check(document.documentElement.dir==='rtl','RTL')
   q('#lang').click()
   check(document.documentElement.dir==='ltr','LTR')
   for(let i=0;i<2;i++){
     document.querySelectorAll('.login input').forEach(e=>e.value='test')
     q('.login button').click()
     await wait(60)
   }
   Array.from(document.querySelectorAll('nav button')).find(b=>b.textContent==='API keys').click()
   await wait(60)
   check(q('td:nth-child(2)').textContent==='<strong>Safe</strong>','escaped record')
   check(document.documentElement.scrollWidth<=innerWidth,'viewport')
   q('[name=Query]').value='applied'
   q('[name=Filter]').value='active'
   q('[name=Sort]').value='id'
   q('[name=direction]').value='asc'
   q('[name=PageSize]').value='10'
   q('.filters button').click()
   await wait(60)
   q('[name=Query]').value='unapplied'
   q('#results button').click()
   await wait(60)
   check(calls.at(-1).data.Query==='applied'&&calls.at(-1).data.Cursor==='next'&&calls.at(-1).data.PageSize===10,'filter snapshot')
   check(calls.at(-1).data.Filter==='active'&&calls.at(-1).data.Sort==='id'&&!calls.at(-1).data.Desc,'applied order and exact filter')
   check(q('section#results table tbody td').textContent==='second-page-row'&&q('.page-number').textContent==='Page 2','second page table')
   // A failed filter change must leave the displayed page's Previous cursor usable.
   q('[name=Query]').value='fail-once'
   q('.filters button').click()
   await wait(60)
   check(q('.page-number').textContent==='Page 2','failed filter kept visible page')
   q('#results button').click()
   await wait(60)
   check(calls.at(-1).data.Query==='applied'&&calls.at(-1).data.Cursor===''&&q('.page-number').textContent==='Page 1','previous after failed filter')
   if(location.hash==='#bulk'){
     Array.from(document.querySelectorAll('nav button')).find(b=>b.textContent==='Customers').click()
     await wait(30)
     q('.tools button').click()
     q('.record-picker summary').click()
     await wait(30)
     const select=q('.record-picker select')
     const choose=id=>{select.value=id;select.dispatchEvent(new Event('change'))}
     choose('first');choose('first')
     Array.from(document.querySelectorAll('.record-picker button')).find(b=>b.textContent==='Next').click()
     await wait(30)
     choose('second')
     check(q('[name=Customer]').value==='first\nsecond','bulk selection across pages')
     q('dialog [name=Reason]').value='test reason'
     q('dialog [name=TOTP]').value='123456'
     q('dialog .primary').click()
     await wait(60)
     check(calls.at(-1).data.Intent==='bulk-review'&&calls.at(-1).data.IDs.join(',')==='first,second','confirmed bulk selection')
   }else if(location.hash==='#reactivate'){
     Array.from(document.querySelectorAll('nav button')).find(b=>b.textContent==='Providers').click()
     await wait(20)
     check(q('.tools button').textContent==='Reactivate retired key','reactivation action')
     q('.tools button').click()
     check(q('dialog [name=Secret]').type==='password','protected reactivation input')
     const n=calls.length
     await wait(4100)
     check(calls.length===n&&!q('table')&&q('nav').hidden&&!q('dialog input'),'idle lock')
   }else{
     q('.tools button').click()
     document.querySelectorAll('dialog input').forEach(e=>e.value='test')
     q('.record-picker summary').click()
     await wait(60)
     Array.from(document.querySelectorAll('.record-picker button')).find(b=>b.textContent==='Next').click()
     await wait(60)
     const picker=q('.record-picker select')
     picker.value='second'
     picker.dispatchEvent(new Event('change'))
     check(q('[name=Customer]').value==='second','record picker continuation')
     q('[name=Scopes] option').selected=true
     q('dialog .primary').click()
     await wait(30)
     const cancel=()=>q('dialog').dispatchEvent(new Event('cancel',{cancelable:true}))
     check(!cancel(),'pending key dismissal')
     await wait(100)
     check(calls.at(-1).data.Intent==='one-time'&&calls.at(-1).data.Data.Customer==='second'&&calls.at(-1).data.Data.Scopes==='senders:read','intent')
     check(!cancel()&&q('dialog pre').textContent.includes('test-only'),'one-time key')
     q('dialog button').click()
     check(!document.body.textContent.includes('test-only'),'clear key')
   }
   document.body.textContent='PASS_BROWSER'
 }catch(e){document.body.textContent='FAIL '+e.message}
})
</script>
"""
with tempfile.TemporaryDirectory() as work:
    root = Path(work)
    html = (assets / "index.html").read_text().replace("<head>", "<head>" + fixture)
    (root / "index.html").write_text(html.replace("assets/", ""))
    for name in ("app.css", "app.js"):
        shutil.copy(assets / name, root)
    shutil.copytree(assets / "fonts", root / "fonts")
    for width, action in product((390, 1440), ("issue", "reactivate", "bulk")):
        out = subprocess.run([browser, "--headless", "--disable-gpu",
                              "--disable-background-networking", "--no-first-run",
                              f"--user-data-dir={work}/profile", f"--window-size={width},840",
                              "--virtual-time-budget=10000", "--dump-dom", (root / "index.html").as_uri()+"#"+action],
                             capture_output=True, text=True, timeout=30)
        if out.returncode or "<body>PASS_BROWSER</body>" not in out.stdout:
            raise SystemExit(out.stderr[-500:] + out.stdout[-500:])
        print("PASS", width, action)
