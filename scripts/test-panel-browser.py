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
 let out={items:[{id:'sample',name:'<strong>Safe</strong>'}],next:'next'}
 if(path.endsWith('start'))out={csrf:'a',captcha:'captcha'}
 if(path.endsWith('login'))out={csrf:'b'}
 if(path.endsWith('verify'))out={csrf:'c',username:'tester',permissions:['keys.read','providers.read'],actions:{'key-issue':'keys','provider-key-reactivate':'providers'},scopes:['senders:read'],idle:4}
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
   check(q('td:nth-child(2)').textContent==='<strong>Safe</strong>','escaped record')
   check(document.documentElement.scrollWidth<=innerWidth,'viewport')
   q('[name=Query]').value='unapplied'
   q('#results button').click()
   await wait(60)
   check(calls.at(-1).data.Query===''&&calls.at(-1).data.Cursor==='next','filter snapshot')
   if(location.hash==='#reactivate'){
     document.querySelectorAll('nav button')[1].click()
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
     q('dialog button').click()
     await wait(30)
     const cancel=()=>q('dialog').dispatchEvent(new Event('cancel',{cancelable:true}))
     check(!cancel(),'pending key dismissal')
     await wait(100)
     check(calls.at(-1).data.Intent==='one-time','intent')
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
    for width, action in product((390, 1440), ("issue", "reactivate")):
        out = subprocess.run([browser, "--headless", "--disable-gpu",
                              "--disable-background-networking", "--no-first-run",
                              f"--user-data-dir={work}/profile", f"--window-size={width},840",
                              "--virtual-time-budget=10000", "--dump-dom", (root / "index.html").as_uri()+"#"+action],
                             capture_output=True, text=True, timeout=30)
        if out.returncode or "<body>PASS_BROWSER</body>" not in out.stdout:
            raise SystemExit(out.stderr[-500:] + out.stdout[-500:])
        print("PASS", width, action)
