// Общая часть двух дизайнов кабинета и мини-аппа (index.html и minimal.html).
// Сервер вставляет этот файл в страницу на место своей метки — отдельного
// запроса за ним нет. Здесь только функции, одинаковые в обоих дизайнах:
// правка делается один раз. Глобальные WEB, STATE, api и прочее объявляет
// основной скрипт страницы, функции обращаются к ним в момент вызова.

// Сторонний чат поддержки: только кабинет в браузере, скрипт ставится один раз.
var CHAT_ON=false;
function mountChat(src){
  if(CHAT_ON||!WEB||!src||!/^https:\/\//i.test(src))return;
  CHAT_ON=true;
  var s=document.createElement('script');s.src=src;s.async=true;document.body.appendChild(s);
}
function guestChat(){api('/api/cabinet/config').then(function(c){mountChat(c.chat_src);},function(){});}
// Параметры ссылки, по которой открыли кабинет: ?promo=, ?plan=, ?ref=, ?inv=
// или ?start=. Работают как /start в чате, их можно сочетать. Хранятся одной
// строкой через перевод строки.
function startParams(){
  var out=[];
  try{var q=new URLSearchParams(location.search);
    ['ref','inv','promo','plan'].forEach(function(k){var v=q.get(k);if(v)out.push(k+'_'+v);});
    var s=q.get('start');if(s)out.push(s);
  }catch(e){}
  // Разделитель — перевод строки: в коде промокода бывает что угодно, кроме
  // пробельных символов.
  return out.map(function(t){return t.replace(/\s/g,'').slice(0,64);}).filter(Boolean).join('\n');
}
// На сервер при входе уходит одно: приглашение в закрытый бот или
// пригласивший друг.
function serverStart(s){
  var t=String(s||'').split('\n');
  return t.filter(function(x){return x.indexOf('inv_')===0;})[0]||t.filter(function(x){return x.indexOf('ref_')===0;})[0]||'';
}
// Код подарка из адресной строки кабинета: ?inv=<код> или ?start=inv_<код>.
// Возвращает {code} даже для пустого ?inv= (экран «В ссылке нет кода»), null —
// если параметра нет вовсе.
function giftURLInv(){
  try{
    var q=new URLSearchParams(location.search);
    if(q.has('inv'))return {code:String(q.get('inv')||'').replace(/\s/g,'').slice(0,64)};
    var s=q.get('start')||'';
    if(s.indexOf('inv_')===0)return {code:s.slice(4).replace(/\s/g,'').slice(0,64)};
  }catch(e){}
  return null;
}
// Код подарка из сохранённого start-параметра (переживает вход и перезагрузку
// после входа/подтверждения почты). null — ссылки на приглашение там нет.
function giftStartInv(s){
  var t=String(s||'').split('\n');
  for(var i=0;i<t.length;i++)if(t[i].indexOf('inv_')===0)return t[i].slice(4);
  return null;
}
// Безопасный предпросмотр подарка: авторизация необязательна (нужна лишь
// победителю для своего исхода), ничего не списывает.
function giftPreview(code){
  var h={'Accept':'application/json'};
  if(typeof TOKEN!=='undefined'&&TOKEN)h['Authorization']='Bearer '+TOKEN;
  return fetch('/api/cabinet/gift?inv='+encodeURIComponent(code||''),{headers:h}).then(function(r){
    if(!r.ok)throw new Error('HTTP '+r.status);
    return r.json();
  });
}
function setDesk(){DESK=!!(DESKMQ&&DESKMQ.matches);try{document.body.classList.toggle('desk',DESK);}catch(e){}}
function avaHTML(ini){return AVA&&AVA_ID&&AVA_ID===avaID()?'<img src="'+AVA+'" alt="">':esc(ini);}
function loadAva(){
  var id=avaID();
  if(!TOKEN||id<=0||AVA_ID===id)return;
  AVA_ID=id;if(AVA){try{URL.revokeObjectURL(AVA);}catch(e){}AVA='';}
  fetch('/api/miniapp/avatar',{headers:{'Authorization':'Bearer '+TOKEN}}).then(function(r){return r.ok?r.blob():null;}).then(function(b){
    if(!b||AVA_ID!==id||!window.URL)return;
    AVA=URL.createObjectURL(b);
    Array.prototype.forEach.call(document.querySelectorAll('[data-ava]'),function(e){e.innerHTML='<img src="'+AVA+'" alt="">';});
  }).catch(function(){});
}
/* Ссылки приходят с сервера, но часть — из конфига страницы подписки: исполняемые схемы не открываем. */
function safeURL(u){return !/^\s*(javascript|data|vbscript|file):/i.test(String(u||''));}
// Ссылку со своей схемой (appone://…) встроенный браузер Telegram не открывает,
// а tg.openLink берёт только http(s). В мини-аппе такие ссылки идут через
// страницу сервера (via): Telegram открывает её во внешнем браузере, а она —
// приложение. В браузере (кабинет) ссылка открывается напрямую.
function openApp(u,via){
  if(!u||!safeURL(u))return;
  if(!WEB&&via&&tg&&tg.openLink){try{tg.openLink(new URL(via,location.href).href);return;}catch(e){}}
  if(/^https?:\/\//i.test(u)){openL(u);return;}
  try{window.location.href=u;}catch(e){}
}
// Переходник живёт сутки от загрузки экрана «Подключить»; экран, открытый
// дольше половины этого срока, при возврате в мини-апп перезапрашивается.
function connectStale(at){return !WEB&&!!at&&Date.now()-at>12*3600*1000;}
function onAppReturn(fn){
  document.addEventListener('visibilitychange',function(){if(!document.hidden)fn();});
  try{if(tg&&tg.onEvent)tg.onEvent('activated',fn);}catch(e){}
}
function isTgLink(u){return /^(https:\/\/t\.me\/|tg:\/\/)/i.test(String(u||''));}
function planTitle(p){return (p.icon?p.icon+' ':'')+(p.name||p.code);}
function daysLeft(ts){var d=Math.ceil((ts*1000-Date.now())/86400000);return d>0?d:0;}
function payTabDrop(w){try{if(w&&!w.closed)w.close();}catch(e){}}
function legalDocs(){return (STATE.menu&&STATE.menu.legal)||[];}
// tgNonce — пара verifier/nonce: nonce уходит в Telegram и попадает в токен,
// verifier — только на наш сервер. Без verifier перехваченный токен не годится.
function tgNonce(){
  try{
    if(!(window.crypto&&crypto.subtle&&crypto.getRandomValues&&window.TextEncoder))return Promise.resolve({v:'',n:''});
    var b=new Uint8Array(32);crypto.getRandomValues(b);
    var v=btoa(String.fromCharCode.apply(null,b)).replace(/\+/g,'-').replace(/\//g,'_').replace(/=+$/,'');
    return crypto.subtle.digest('SHA-256',new TextEncoder().encode(v)).then(function(h){
      return {v:v,n:Array.prototype.map.call(new Uint8Array(h),function(x){return ('0'+x.toString(16)).slice(-2);}).join('')};
    },function(){return {v:'',n:''};});
  }catch(e){return Promise.resolve({v:'',n:''});}
}

// Значение внутри onclick="…('значение')": экранируются и HTML, и строка JS,
// включая переводы строк — иначе обработчик кнопки ломается.
function jsq(s){return String(s==null?'':s).replace(/\\/g,'\\\\').replace(/'/g,"\\'").replace(/&/g,'&amp;').replace(/"/g,'&quot;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/\n/g,'\\n').replace(/\r/g,'\\r');}
// Копирование без Clipboard API (старые WebView).
function fallbackCopy(t){try{var ta=document.createElement('textarea');ta.value=t;ta.setAttribute('readonly','');ta.style.position='fixed';ta.style.left='-9999px';document.body.appendChild(ta);ta.select();ta.setSelectionRange(0,String(t).length);var ok=document.execCommand('copy');document.body.removeChild(ta);return ok;}catch(e){return false;}}
async function post(path,body){return api(path,{method:'POST',body:JSON.stringify(body||{})});}
function mkErr(st,m,den){var e=new Error(m||('HTTP '+st));e.status=st;e.denied=!!den;return e;}
// Экраны результата активации подарка по общему образцу 05/08. Общие для
// обеих тем кабинета и мини-аппа; тексты отказов — те же, что в образце 04.
function giftOutcomeHTML(dto){
  var o=String((dto&&dto.outcome)||'');
  var until=String((dto&&dto.until)||'');
  var title='',body='',action='';
  var p=function(t){return '<p class="giftp">'+esc(t)+'</p>';};
  var pm=function(t){return '<p class="giftp muted" style="font-size:12.5px">'+esc(t)+'</p>';};
  var btn=function(label,fn){return '<button class="btn" style="margin-top:12px" onclick="'+fn+'">'+esc(label)+'</button>';};
  if(o==='gift_activated'){
    title='🎁 Подарок активирован';
    body=p(until?('Подписка до '+until+'.'):'Подписка активирована.');
    action=btn('Подключить VPN','giftOpenConnect()');
  }else if(o==='already_owned'){
    title='Вы уже получили подарок';
    body=p(until?('Подписка до '+until+'.'):'Подписка уже активна в вашем аккаунте.');
    action=btn('Моя подписка','giftOpenSub()');
  }else if(o==='checking'||o==='status_checking'||o==='activating'){
    if(o==='status_checking'){
      title='Уточняем статус…';
      body=p('Проверяем, появилась ли подписка в вашем аккаунте.');
    }else if(o==='activating'){
      title='Активируем подарок…';
      body=p('Настраиваем VPN для вас.');
    }else{
      title='Проверяем активацию';
      body=p('Ответ задерживается. Проверьте статус через пару минут.');
      action=btn('Проверить статус','giftStatusCheck(this)');
    }
  }else if(o==='squad_unavailable'){
    title='Обычные серверы временно недоступны';
    body=p('Подарок не использован. Попробуйте позже по той же ссылке.');
    action=btn('Попробовать снова','giftActivate(this)');
  }else if(o==='refused'){
    title='Не удалось активировать подарок';
    body=p('Подписка не выдана. Подарок можно забрать по этой же ссылке до окончания срока активации.');
    action=btn('Попробовать снова','giftActivate(this)');
  }else if(o==='trial_used'){
    title='У вас уже был пробный период';
    body=p('Подарок доступен только тем, у кого ещё не было подписки или пробного периода.')+
      pm('Подарок не использован. Можете передать ссылку другу.');
  }else if(o==='subscribed'){
    title='У вас уже была подписка';
    body=p('Подарок можно получить только до первой подписки или пробного периода.')+
      pm('Подарок не использован. Можете передать ссылку другу.');
  }else if(o==='blocked'){
    title='Активация недоступна';
    body=p('Для этого аккаунта доступ ограничен. Если это ошибка, обратитесь в поддержку.');
  }else if(o==='check_failed'){
    title='Не удалось проверить аккаунт';
    body=p('Подарок не использован. Попробуйте ещё раз через несколько минут.');
    action=btn('Проверить ещё раз','giftActivate(this)');
  }else{
    return '';
  }
  return giftStateCard(title,body,action);
}
// true — ссылку открыл сам Telegram.
function openSmart(u){if(isTgLink(u)&&tg&&tg.openTelegramLink){try{tg.openTelegramLink(u);return true;}catch(e){}}openL(u);return false;}
