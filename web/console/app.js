'use strict'
const $ = s => document.querySelector(s)
const view = $('#view'), nav = $('nav'), notice = $('#status'), modal = $('dialog')
let appliedFilters, locked=false, pendingAction=false, keyVisible=false
let fa = true, csrf = '', profile, current, page = '', historyStack = [], busy = false
const t = (en, persian) => fa ? persian : en
const el = (tag, text, attrs = {}) => {
  const node = document.createElement(tag)
  if (text !== undefined) node.textContent = text
  Object.assign(node, attrs)
  return node
}
const btn = (label, fn) => el('button', label, {type:'button', onclick:fn})
const field = (form, key, label, type='text', optional=false) => {
  const wrap = el('label',label)
  const input = el('input',undefined,{name:key, type, required:!optional, autocomplete:'off', dir:'ltr'})
  wrap.append(input)
  form.append(wrap)
  return input
}
const modules = [
 ['operations','Operations','وضعیت سامانه'],['customers','Customers','مشتریان'],['keys','API keys','کلیدهای دسترسی'],
 ['senders','Senders','خطوط ارسال'],['senders/history','Sender history','تاریخچه خطوط'],['providers','Providers','ارائه‌دهندگان'],
 ['pricing','Pricing · toman','تعرفه‌ها · تومان'],['wallets','Wallets · toman','کیف پول · تومان'],['wallets/summary','Total balance · toman','مجموع موجودی · تومان'],['wallets/ledger','Ledger · toman','دفتر مالی · تومان'],
 ['wallets/reconcile','Discrepancies','مغایرت‌ها','wallets.reconcile'],['messages','Messages','پیام‌ها'],
 ['messages/review','Needs review','نیازمند بررسی'],['messages/history','Status history','تاریخچه وضعیت'],['inbound','Inbox','دریافتی‌ها'],
 ['operations/jobs','Queue','صف پردازش'],['operations/cooldowns','Provider delays','توقف ارائه‌دهندگان'],
 ['audit','Audit trail','رویدادها'],['audit/legacy','CLI history','تاریخچه دستورات'],['sessions','My sessions','نشست‌های من','self']
]
const actions = [
 ['customer-create','Create','ایجاد','Name'],['customer-rename','Rename','تغییر نام','Customer Name'],
 ['customer-enable','Enable','فعال‌سازی','Customer'],['customer-disable','Disable','غیرفعال‌سازی','Customer'],
 ['key-issue','Issue key','صدور کلید','Customer Scopes Expires?'],['key-revoke','Revoke','لغو کلید','Key'],
 ['sender-create','New sender','خط جدید','Number Label Sender?'],
 ['provider-key-create','New credential','کلید جدید','Label Secret'],
 ['provider-key-rotate','Rotate','تعویض کلید','Key Secret'],
 ['provider-key-reactivate','Reactivate retired key','فعال‌سازی مجدد کلید قبلی','Key Secret'],
 ['providers/balance','Balance','موجودی','Key'],
 ['customer-price-set','Set price','ثبت تعرفه','Customer Amount'],
 ['wallet-topup','Top up','افزایش موجودی','Customer Amount Idempotency'],
 ['wallet-adjust','Adjust','اصلاح موجودی','Customer Amount Idempotency Original?'],
 ['status-recheck','Recheck status','بررسی مجدد وضعیت','Message'],
 ['message-content','View content','نمایش متن','Message'],['inbound-content','View content','نمایش متن','Message'],
 ...['sender','provider-key'].flatMap(prefix => {
   const id = prefix==='sender' ? 'Sender' : 'Key'
   return [['enable','Enable','فعال‌سازی',''],['disable','Disable','غیرفعال‌سازی',''],['assign','Assign','تخصیص',' Customer'],
     ['unassign','Unassign','لغو تخصیص',' Customer'],['reassign','Transfer','انتقال',' Customer Previous']]
     .map(([op,en,fa,suffix])=>[prefix+'-'+op,en,fa,id+suffix])
 }),
 ['pause-admission','Pause admission','توقف پذیرش',''],['resume-admission','Resume admission','ادامه پذیرش',''],
 ['pause-inbound','Pause inbox','توقف دریافت',''],['resume-inbound','Resume inbox','ادامه دریافت','']
]
const labels = {
 Customer:['Customer UUID','شناسه مشتری'], Name:['Name','نام'], Sender:['Sender ID','شناسه خط'],
 Number:['Service number (98…)','شماره خط (۹۸…)'], Label:['Label','عنوان'], Key:['Key UUID','شناسه کلید'],
 Secret:['New provider secret','کلید محرمانه جدید'], Previous:['Previous customer UUID','شناسه مشتری قبلی'],
 Amount:['Amount (toman)','مبلغ (تومان)'], Original:['Original ledger UUID','شناسه تراکنش اصلی'],
 Idempotency:['Unique operation reference, reuse on retry','شناسه یکتای عملیات، ثابت در تلاش مجدد'],
 Message:['Message UUID','شناسه پیام'], Scopes:['Scopes, comma separated','مجوزها با جداکننده کاما'],
 Expires:['Expiration (RFC3339)','انقضا (RFC3339)'], Reason:['Reason (no secrets)','دلیل (بدون اطلاعات محرمانه)']
}
function message(text) {
  notice.textContent = text
  if (modal.open && $('dialog output')) $('dialog output').textContent = text
}
async function request(path,data={}) {
  if(busy) return
  busy=true
  message(t('Working…','در حال پردازش…'))
  document.body.setAttribute('aria-busy','true')
  try {
    const res=await fetch('api/v1/'+path,{method:'POST',headers:{'Content-Type':'application/json','X-CSRF':csrf},
      body:JSON.stringify(data),cache:'no-store',redirect:'error',credentials:'same-origin'})
    const out=await res.json()
    if(!res.ok && !out.results){
      if(res.status===401 && profile){pendingAction=false;location.reload();return}
      const hint = out.code==='FRESH_TOTP_REQUIRED' ? t('Wait for a new authenticator code.','منتظر کد جدید برنامه بمانید.') :
        res.status===429 ? t('Too many attempts. Try later.','تلاش بیش از حد. بعداً امتحان کنید.') :
        res.status===401 ? t('Verification failed.','تأیید ناموفق بود.') : t('Request failed.','درخواست ناموفق بود.')
      message(hint+' '+out.code+' · '+out.request_id)
      return
    }
    message('')
    if(out.csrf) csrf=out.csrf
    const idle = out.remaining || out.idle || profile?.idle
    if(idle){
      clearTimeout(idleTimer)
      idleTimer=setTimeout(lockScreen,idle*1000)
    }
    return out
  } catch { message(t('Connection failed. Check the result before retrying.','ارتباط قطع شد. پیش از تلاش مجدد نتیجه را بررسی کنید.')) }
  finally {busy=false;document.body.removeAttribute('aria-busy')}
}
function lockScreen(){
  if (busy || pendingAction) { idleTimer=setTimeout(lockScreen,1000);return }
  locked=true
  profile=undefined
  csrf=''
  keyVisible=false
  if(modal.open)modal.close()
  $('dialog form').replaceChildren()
  nav.replaceChildren()
  nav.hidden=$('#logout').hidden=true
  view.replaceChildren(btn(t('Return to sign in','بازگشت به ورود'),()=>location.reload()))
  message(t('Session inactive','نشست غیرفعال است'))
}
let idleTimer
let challenge
async function start() {
  const out=await request('auth/start')
  if(!out)return
  if(out.username) return home(out)
  challenge=out
  login(false)
}
function login(verify) {
  const form=el('form',undefined,{className:'login'})
  form.append(el('h1',verify?t('Verify access','تأیید ورود'):t('Administrator sign in','ورود مدیران')))
  if(!verify){
    field(form,'Username',t('Username','نام کاربری')).autocomplete='username'
    field(form,'Password',t('Password','گذرواژه'),'password').autocomplete='current-password'
    form.append(el('img',undefined,{src:'data:image/png;base64,'+challenge.image,alt:t('Security code','کد امنیتی')}),
      el('audio',undefined,{controls:true,src:'data:audio/wav;base64,'+challenge.audio}))
    field(form,'Answer',t('Digits shown or spoken','ارقام تصویر یا صدا')).inputMode='numeric'
  }else{
    field(form,'SMS',t('SMS code · 2 minutes','کد پیامک · ۲ دقیقه')).inputMode='numeric'
    field(form,'TOTP',t('Authenticator code','کد برنامه احراز هویت')).inputMode='numeric'
  }
  form.append(el('button',verify?t('Sign in','ورود'):t('Send code','ارسال کد'),{className:'primary'}),
    btn(verify?t('Start over','شروع مجدد'):t('New challenge','کد جدید'),start))
  view.replaceChildren(form)
  form.onsubmit=async ev=>{
    ev.preventDefault()
    if(busy)return
    const input=Object.fromEntries(new FormData(form))
    if(!verify)input.Captcha=challenge.captcha
    const res=await request(verify?'auth/verify':'auth/login',input)
    form.reset()
    if(res?.username)return home(res)
    if(res){challenge=null;return login(true)}
    if(!verify){const msg=notice.textContent;await start();message(msg)}
  }
}
const columns = {wallets:'کیف پول‌ها',id:'شناسه',name:'نام',active:'فعال',created_at:'زمان ایجاد',customer_id:'شناسه مشتری',prefix:'پیشوند',scopes:'مجوزها',expires_at:'تاریخ انقضا',service_number:'شماره خط',label:'عنوان',sender_id:'شناسه خط',enabled:'فعال',valid_from:'شروع',valid_until:'پایان',is_global:'سراسری',unit_price_toman:'تعرفه (تومان)',effective_from:'شروع',effective_until:'پایان',actor:'عامل',balance_toman:'موجودی (تومان)',updated_at:'زمان تغییر',sequence:'ردیف',amount_toman:'مبلغ (تومان)',balance_before_toman:'موجودی قبلی',balance_after_toman:'موجودی جدید',operation:'عملیات',original_entry_id:'تراکنش اصلی',kind:'نوع',ref:'مرجع',provider_customer_id:'شناسه نزد ارائه‌دهنده',recipient:'گیرنده',status:'وضعیت',verification_state:'وضعیت تأیید',financial_state:'وضعیت مالی',finalization_reason:'علت نهایی‌سازی',charge_toman:'هزینه (تومان)',charge_entry_id:'تراکنش هزینه',submitted_at:'زمان ارسال',message_id:'شناسه پیام',observed_at:'زمان ثبت',provider_code:'کد ارائه‌دهنده',normalized_state:'وضعیت',sender:'فرستنده',received_at:'زمان دریافت',processing_ready:'آمادگی پردازش',submit_waiting_since:'شروع انتظار ارسال',status_waiting_since:'شروع انتظار وضعیت',status_enabled:'استعلام فعال',worker_recent:'فعالیت اخیر پردازشگر',sending_enabled:'ارسال فعال',inbound_enabled:'دریافت فعال',admission_open:'پذیرش باز',admission_paused:'توقف پذیرش',inbound_paused:'توقف دریافت',jobs:'صف',cooldowns:'توقف‌ها',inbound_checkpoint:'آخرین همگام‌سازی',customers:'مشتریان',reviews:'بررسی‌ها',due_at:'سررسید',lease_until:'مهلت پردازش',attempts:'تلاش‌ها',last_error_code:'آخرین خطا',blocked_until:'توقف تا',at:'زمان',action:'اقدام',target:'هدف',request_id:'شناسه درخواست',method:'روش',agent:'شناسه مرورگر',outcome:'نتیجه',details:'جزئیات',object_id:'شناسه مورد',seen:'آخرین فعالیت'}
function home(data) {
  profile=data
  nav.hidden=$('#logout').hidden=false
  $('#logout').textContent=t('Sign out','خروج')
  nav.replaceChildren(el('small',data.username))
  const allowed=modules.filter(([path,,,permission])=>permission==='self'||data.permissions.includes(permission||path.split('/')[0]+'.read'))
  for(const entry of allowed)nav.append(btn(t(entry[1],entry[2]),()=>openView(entry)))
  openView(current||allowed[0])
}
function openView(entry){
  if(busy)return
  current=entry;historyStack=[];page=''
  const [path,en,faLabel]=entry
  for(const item of nav.querySelectorAll('button'))item.classList.toggle('selected',item.textContent===t(en,faLabel))
  const tools=el('div',undefined,{className:'tools'})
  for(const action of actions){
    const op=action[0]
    if(profile.actions[op]===path)tools.append(btn(t(action[1],action[2]),()=>edit(action)))
  }
  const filters=el('form',undefined,{className:'filters'})
  filters.append(el('input',undefined,{name:'Query',placeholder:t('Search','جستجو')}),
    el('input',undefined,{name:'Filter',placeholder:t('Exact value','مقدار دقیق')}))
  const sort=el('select',undefined,{name:'Sort'})
  for(const [v,title] of [['',t('Default order','ترتیب پیش‌فرض')],['id','ID']])sort.append(el('option',title,{value:v}))
  const dir=el('select',undefined,{name:'direction'})
  dir.append(el('option',t('Descending','نزولی'),{value:'desc'}),el('option',t('Ascending','صعودی'),{value:'asc'}))
  filters.append(sort,dir,el('button',t('Apply','اعمال'),{className:'primary'}))
  const applyFilters=()=>{
    if(busy)return
    appliedFilters=Object.fromEntries(new FormData(filters))
    historyStack=[];page='';load()
  }
  filters.onsubmit=e=>{e.preventDefault();applyFilters()}
  view.replaceChildren(el('h1',t(en,faLabel)),tools,filters,el('div',undefined,{id:'results'}))
  applyFilters()
}
async function load(){
  const params=appliedFilters
  const out=await request(current[0],{Query:params.Query,Filter:params.Filter,Sort:params.Sort,Desc:params.direction==='desc',Cursor:page})
  if(!out)return
  const root=$('#results'),wrap=el('div',undefined,{className:'scroll'}),table=el('table')
  root.replaceChildren(wrap)
  if(out.items.length){
    const head=el('tr')
    for(const k of Object.keys(out.items[0]))head.append(el('th',fa && columns[k] || k.replaceAll('_',' ')))
    table.append(head)
    for(const row of out.items){
      const tr=el('tr')
      for(const v of Object.values(row))tr.append(el('td',v===null?'—':typeof v==='boolean'?(v?t('Yes','بله'):t('No','خیر')):typeof v==='object'?JSON.stringify(v):String(v),{dir:'auto'}))
      table.append(tr)
    }
    wrap.append(table)
  }else wrap.append(el('p',t('No matching records','موردی پیدا نشد')))
  if(historyStack.length)root.append(btn(t('Previous','قبلی'),()=>{page=historyStack.pop();load()}))
  if(out.next)root.append(btn(t('Next','بعدی'),()=>{historyStack.push(page);page=out.next;load()}))
}
function edit([op,en,faLabel,fields]){
  const form=$('dialog form'),read=op==='providers/balance'
  const bulk=/^(customer|sender)-(enable|disable)$/.test(op)
  form.replaceChildren(el('h2',t(en,faLabel)))
  if(bulk)form.append(el('p',t('Enter one ID per line, up to 25.','هر شناسه در یک خط، حداکثر ۲۵ شناسه.')))
  for(const f of (fields+(read?'':' Reason')).trim().split(' ')){
    const k=f.replace('?','')
    if(bulk && (k==='Customer'||k==='Sender')){
      const label=el('label',t(...labels[k]))
      label.append(el('textarea',undefined,{required:true,name:k,dir:'ltr',rows:4}))
      form.append(label)
      continue
    }
    const input=field(form,k,(op==='provider-key-reactivate' && k==='Secret' ? t('Retired provider secret','کلید محرمانه قبلی') : t(...labels[k]))+(f.endsWith('?')?t(' (optional)',' (اختیاری)'):''),k==='Secret'?'password':'text',f.endsWith('?'))
    if(k==='Scopes'){
      input.placeholder=profile.scopes.join(',')
      form.append(el('small',t('Allowed scopes','مجوزهای مجاز')+' · '+profile.scopes.join(', ')))
    }
    if(k==='Amount')input.pattern='-?[0-9]+'
  }
  if(!read)field(form,'TOTP',t('Fresh authenticator code','کد جدید برنامه احراز هویت')).inputMode='numeric'
  form.append(el('output'),el('button',t('Review','بررسی'),{className:'primary'}),btn(t('Cancel','انصراف'),()=>{if(!pendingAction)modal.close()}))
  modal.showModal()
  form.onsubmit=async ev=>{
    ev.preventDefault()
    if(busy)return
    const data=Object.fromEntries(new FormData(form)),totp=data.TOTP
    delete data.TOTP
    if(data.Amount){data.Amount=Number(data.Amount);if(!Number.isSafeInteger(data.Amount))return message(t('Invalid amount','مبلغ نامعتبر'))}
    let ids=[]
    if(bulk){const key=op.startsWith('customer')?'Customer':'Sender';ids=data[key].split('\n').filter(Boolean);delete data[key]}
    const preview={...data}
    if(preview.Secret)preview.Secret='••••'
    const path=read?op:'actions/'+op
    let res
    pendingAction=true
    for(const input of form.elements)input.disabled=true
    try {
      if(read) res=await request(path,{Data:data})
      else {
        const review=await request(path,{Data:data,IDs:ids,Prepare:true})
        if(!review?.intent)return
        if(!confirm(t('Confirm','تأیید')+' · '+t(en,faLabel)+'\n'+JSON.stringify(preview,null,2)+'\n'+ids.join('\n')))return
        res=await request(path,{Data:data,TOTP:totp,IDs:ids,Intent:review.intent})
      }
    } finally {
      pendingAction=false
      for(const input of form.elements)input.disabled=false
      if(form.elements.TOTP)form.elements.TOTP.value=''
    }
    if(!res)return
    keyVisible=Boolean(res.api_key)
    const result = keyVisible ? t('Save this key now. It cannot be shown again.','کلید را اکنون ذخیره کنید. نمایش دوباره ممکن نیست.') :
      res.failed ? (res.succeeded ? t('Some changes failed','برخی تغییرات ناموفق بود') : t('No changes succeeded','هیچ تغییری اعمال نشد')) :
      res.replayed ? t('Already processed. No new charge.','قبلاً ثبت شده است. تراکنش جدیدی ثبت نشد.') : t('Completed','انجام شد')
    form.replaceChildren(el('h2',t('Result','نتیجه')),el('p',result),
      el('pre',JSON.stringify(res,null,2),{dir:'ltr'}),btn(keyVisible?t('I saved the key','کلید را ذخیره کردم'):t('Close','بستن'),()=>{keyVisible=false;form.replaceChildren();modal.close()}))
    form.onsubmit=e=>e.preventDefault()
  }
}
modal.oncancel=e=>{if(pendingAction||keyVisible)e.preventDefault()}
modal.onclose=()=>{$('dialog form').replaceChildren();if(!locked)load()}
addEventListener('beforeunload',e=>{if(pendingAction||keyVisible){e.preventDefault();e.returnValue=true}})
$('#logout').onclick=async()=>{if(await request('auth/logout'))location.reload()}
$('#lang').onclick=()=>{
  if(busy||locked)return
  fa=!fa
  document.documentElement.lang=fa?'fa':'en'
  document.documentElement.dir=fa?'rtl':'ltr'
  $('#lang').textContent=t('فارسی','English')
  if(profile)home(profile);else if(csrf)login(!challenge);else start()
}
addEventListener('pageshow',e=>{if(e.persisted)location.reload()})
start()
