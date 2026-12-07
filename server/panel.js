// Wspólny skrypt panelu administratora i panelu brygadzisty.
// base: "/admin" albo "/brygadzista".
const N={dostepny:'dostępny',brak_polaczenia:'brak połączenia',wezwany:'wezwany',brak_odpowiedzi:'brak odpowiedzi',idzie:'idzie',przerwa:'przerwa'};
function esc(s){return String(s==null?'':s).replace(/[&<>"]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]))}
function ago(ms){const s=Math.max(0,Math.round(ms/1000));if(s<60)return s+' s';const m=Math.floor(s/60);if(m<60)return m+' min';const h=Math.floor(m/60);return h+' h '+(m%60)+' min'}
function sec(v){return v?Math.round(v)+' s':'–'}
function battery(t){if(t.battery<0)return '–';return t.battery+'%'+(t.charging?' ⚡':'')}

function renderAlerts(d){
  const br=d.breakAlerts||[];
  if(!d.alerts.length&&!br.length)return '';
  let h='<div class="alerts">';
  for(const a of d.alerts){h+='<div class="alert"><b>'+esc(a.station)+'</b>: '+esc(a.worker)+' nie odpowiada od '+ago(d.now-a.at)+'</div>'}
  for(const b of br){h+='<div class="alert brk"><b>'+esc(b.worker)+'</b>: przerwa trwa już '+ago(d.now-b.at)+'</div>'}
  return h+'</div>';
}
function hhmm(ms){const t=new Date(ms);return String(t.getHours()).padStart(2,'0')+':'+String(t.getMinutes()).padStart(2,'0')}

function renderTerminals(d){
  let h='<table><tr><th>Pracownik</th><th>Połączony</th><th>Adres IP</th><th>Wersja</th><th>Bateria</th><th>ID terminala</th></tr>';
  for(const t of d.terminals){
    const low=t.battery>=0&&t.battery<=20&&!t.charging;
    h+='<tr><td>'+(t.worker?esc(t.worker):'<i>nikt nie zalogowany</i>')+'</td><td>'+(t.online?'tak':'nie ('+ago(d.now-t.since)+')')+'</td><td>'+esc(t.ip)+'</td><td>'+esc(t.version||'')+'</td><td'+(low?' class="low"':'')+'>'+battery(t)+'</td><td><code>'+esc(t.device)+'</code></td></tr>'}
  if(!d.terminals.length)h+='<tr><td colspan="6">Żaden terminal nie jest połączony.</td></tr>';
  return h+'</table>';
}

function mins(s){if(!s)return '–';const m=Math.round(s/60);return m<60?m+' min':Math.floor(m/60)+' h '+(m%60)+' min'}
function statTable(rows,first,breaks){
  let h='<table><tr><th>'+first+'</th><th>Wezwania</th><th>Potwierdzone</th><th>Średni czas</th><th>Mediana</th><th>Najdłużej</th><th>Bez odpowiedzi (wygasłe)</th><th>Alert do brygadzisty</th><th>Anulowane</th>'+(breaks?'<th>Przerwy</th><th>Czas przerw</th>':'')+'</tr>';
  for(const r of rows){h+='<tr><td>'+esc(r.name)+'</td><td>'+r.calls+'</td><td>'+r.acks+'</td><td>'+sec(r.avgSec)+'</td><td>'+sec(r.medianSec)+'</td><td>'+sec(r.maxSec)+'</td><td>'+r.expired+'</td><td>'+r.escalated+'</td><td>'+r.cancelled+'</td>'+(breaks?'<td>'+(r.breaks||0)+'</td><td>'+mins(r.breakSec)+'</td>':'')+'</tr>'}
  if(!rows.length)h+='<tr><td colspan="'+(breaks?11:9)+'">Brak wezwań w tym okresie.</td></tr>';
  return h+'</table>';
}

let statPeriod='dzis';
async function loadStats(base){
  const el=document.getElementById('statystyki');
  try{
    const r=await fetch(base+'/statystyki?okres='+statPeriod,{cache:'no-store'});const s=await r.json();
    let h='<p>';
    for(const [k,l] of [['dzis','Dziś'],['7dni','7 dni'],['30dni','30 dni']]){h+='<button class="per'+(k===statPeriod?' on':'')+'" data-p="'+k+'">'+l+'</button> '}
    h+='</p><p>Czas reakcji = od wezwania do „IDĘ” na terminalu. Przerwy = zakończone w tym okresie.</p>';
    h+='<h3>Pracownicy</h3>'+statTable((s.workers||[]).concat(s.total.calls||s.total.breaks?[s.total]:[]),'Pracownik',true);
    h+='<h3>Stoły</h3>'+statTable(s.stations||[],'Stół');
    el.innerHTML=h;
    el.querySelectorAll('button.per').forEach(b=>b.onclick=()=>{statPeriod=b.dataset.p;loadStats(base)});
  }catch(e){el.textContent='Nie udało się pobrać statystyk'}
}

// Podgląd admina na jednym ekranie: liczniki, kafelki stołów i zalogowanych.
function renderBoard(d){
  const byStation={};for(const w of d.workers){if(w.station&&w.status!=='dostepny'&&w.status!=='brak_polaczenia')byStation[w.station]=w}
  const st={};for(const w of d.workers)st[w.name]=w;
  const tc={};for(const t of (d.tableCalls||[]))tc[t.station]=t;
  const rq={};for(const r of (d.requests||[]))rq[r.station]=r;
  const tOn=d.tablets.filter(t=>t.online).length;
  const logged=d.terminals.filter(t=>t.worker);
  const free=d.terminals.filter(t=>!t.worker);
  const calls=d.workers.filter(w=>w.status==='wezwany'||w.status==='brak_odpowiedzi'||w.status==='idzie').length;
  const noAns=d.workers.filter(w=>w.status==='brak_odpowiedzi').length;
  const lowBat=d.terminals.filter(t=>t.online&&t.battery>=0&&t.battery<=20&&!t.charging).length;
  const offW=d.workers.filter(w=>!w.online&&w.status!=='przerwa').length;
  const onBreak=d.workers.filter(w=>w.status==='przerwa').length;
  const k=(v,l,cls)=>'<div class="kpi'+(cls?' '+cls:'')+'"><b>'+v+'</b><span>'+l+'</span></div>';
  let h='<div class="kpis">'+k(tOn+' / '+d.tablets.length,'stoły online',tOn<d.tablets.length?'warn':'')+k(logged.length,'zalogowani')+k(offW,'zalogowani bez połączenia',offW?'warn':'')+k(onBreak,'na przerwie',onBreak?'brk':'')+k(calls,'wezwania w toku')+k(noAns,'bez odpowiedzi',noAns?'bad':'')+k(lowBat,'niska bateria',lowBat?'warn':'')+'</div>';
  h+='<h2>Stoły <small>'+tOn+' online z '+d.tablets.length+'</small></h2><div class="tiles">';
  for(const t of d.tablets){
    const w=t.station&&byStation[t.station];
    h+='<div class="tile '+(t.online?'':'off ')+(w?w.status:'')+'" title="ID '+esc(t.device)+(t.ip?' · '+esc(t.ip):'')+(t.version?' · wersja '+esc(t.version):'')+'">'
      +'<div class="nm"><i class="dot'+(t.online?' on':'')+'"></i>'+(t.station?esc(t.station):'<i>bez stołu</i>')+'</div>'
      +'<div class="sub">'+(w?esc(w.name)+' · '+N[w.status]+' '+ago(d.now-w.since):(t.online?'online':'offline'))+'</div>'
      +(t.station&&tc[t.station]?'<div class="sub">'+(tc[t.station].ackAt?'idzie do ':'wezwany przez ')+esc(tc[t.station].from)+'</div>':'')
      +(t.station&&rq[t.station]?'<div class="sub"><b>Prośba:</b> '+esc(rq[t.station].reason)+(rq[t.station].takenBy?' · '+esc(rq[t.station].takenBy):'')+'</div>':'')
      +'</div>'}
  if(!d.tablets.length)h+='<p class="hint">Żaden tablet jeszcze się nie połączył.</p>';
  h+='</div><h2>Zalogowani na terminalach <small>'+logged.length+'</small></h2><div class="tiles">';
  for(const t of logged){
    const w=st[t.worker]||{status:t.online?'dostepny':'brak_polaczenia'};
    const low=t.battery>=0&&t.battery<=20&&!t.charging;
    h+='<div class="tile '+(t.online?'':'off ')+w.status+'" title="Terminal '+esc(t.device)+(t.ip?' · '+esc(t.ip):'')+(t.version?' · wersja '+esc(t.version):'')+'">'
      +'<div class="nm"><i class="dot'+(t.online?' on':'')+'"></i>'+esc(t.worker)+(t.foreman?' <span class="tag">B</span>':'')+'</div>'
      +'<div class="sub"><span class="st '+w.status+'">'+N[w.status]+'</span>'+(w.station&&w.status!=='dostepny'?' <b>'+esc(w.station)+'</b>':'')
      +(w.status==='przerwa'?' od '+hhmm(w.since)+' · '+ago(d.now-w.since):'')
      +(w.status==='przerwa'?'':(t.online?' <span'+(low?' class="low"':'')+'>'+battery(t)+'</span>':' '+ago(d.now-t.since)))+'</div></div>'}
  if(!logged.length)h+='<p class="hint">Nikt nie jest zalogowany.</p>';
  h+='</div>';
  if(free.length){h+='<h2>Terminale bez logowania <small>'+free.length+'</small></h2><div class="chips">'+free.map(t=>'<span title="'+esc(t.ip)+(t.version?' · wersja '+esc(t.version):'')+'"><code>'+esc(t.device)+'</code> '+battery(t)+'</span>').join('')+'</div>'}
  return h;
}
