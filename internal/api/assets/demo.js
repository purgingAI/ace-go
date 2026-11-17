/* ACE demo console: greeting, a readable 3-feature map, and a doc-grounded agent. */
const $ = id => document.getElementById(id);
const esc = s => String(s).replace(/[&<>"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]));

/* ════════ the face ════════════════════════════════════════════
   Same sculpted head as the main console, compacted: an ovoid displaced by a
   relief field (brow, sockets, nose, cheeks, chin) and lit, rather than a ball
   of dots — a surface of revolution never reads as a face. */
function buildFace(cv){
  if(!cv) return null;
  const ctx=cv.getContext("2d");
  const H=128,W=92,D=84,S=16,R=24,EY=-20,EX=36;
  const PW=[[-1,.30],[-.8,.58],[-.5,.80],[-.18,.94],[.16,1],[.48,.95],[.8,.76],[1,.40]];
  const prof=t=>{for(let i=0;i<PW.length-1;i++){const[a,va]=PW[i],[b,vb]=PW[i+1];
    if(t>=a&&t<=b)return va+(vb-va)*((t-a)/(b-a));}return t<PW[0][0]?PW[0][1]:PW[PW.length-1][1];};
  const g2=(dx,dy,sx,sy)=>Math.exp(-(dx*dx)/(2*sx*sx)-(dy*dy)/(2*sy*sy));
  const relief=(x,y)=>{const ax=Math.abs(x);let d=0;
    d+=7.5*g2(ax-18,y-(EY-25),26,11); d-=8*g2(ax-EX,y-EY,19,13);
    d+=15*g2(x,y-(EY+16),8,30); d+=11*g2(x,y-(EY+46),12,11);
    d+=5.5*g2(ax-50,y-(EY+20),22,24); d+=3*g2(x,y-(EY+68),7,9);
    d+=6.5*g2(x,y-(EY+112),24,20); return d;};
  const surfZ=(x,y)=>{const p=prof(Math.max(-1,Math.min(1,-y/H))),hw=W*p;if(hw<=0)return 0;
    const s=Math.max(-1,Math.min(1,x/hw));return Math.sqrt(Math.max(0,1-s*s))*D*p+relief(x,y);};
  const pts=[],tris=[],edges=[],rings=[];
  const add=(x,y,z,c,w)=>(pts.push({x,y,z,c,w:w==null?1:w}),pts.length-1);
  for(let s=0;s<S;s++){const t=1-(s/(S-1))*2,p=prof(t),y=-t*H,row=[];
    for(let i=0;i<R;i++){const a=i/R*6.283,zf=.88+.12*(.5+.5*Math.cos(a)),x=Math.sin(a)*W*p;
      let z=Math.cos(a)*D*p*zf;const f=Math.max(0,Math.cos(a));z+=relief(x,y)*f*f;
      row.push(add(x,y,z,"skull",.42));}rings.push(row);}
  for(let s=0;s<S-1;s++)for(let i=0;i<R;i++){const j=(i+1)%R;
    tris.push([rings[s][i],rings[s][j],rings[s+1][j]],[rings[s][i],rings[s+1][j],rings[s+1][i]]);}
  const crown=add(0,-H-6,0,"skull",.42),chin=add(0,H-6,30,"skull",.42);
  for(let i=0;i<R;i++){const j=(i+1)%R;tris.push([crown,rings[0][j],rings[0][i]],
    [chin,rings[S-1][i],rings[S-1][j]]);}
  const chain=(a,w)=>{for(let i=0;i<a.length-1;i++)edges.push([a[i],a[i+1],w]);};
  const on=(x,y,l)=>surfZ(x,y)+(l==null?2:l);
  const eyes=[];
  for(const sx of[-1,1]){const r=17,lt=[],lb=[];
    for(let i=0;i<=10;i++){const u=i/10,x=sx*EX+(-r+2*r*u),bw=Math.sin(u*Math.PI);
      lt.push(add(x,EY-bw*8.5,on(x,EY-bw*8.5,3),"eye",.95));
      if(i>0&&i<10)lb.push(add(x,EY+bw*5.5,on(x,EY+bw*5.5,2.5),"eye",.8));}
    chain(lt,.85);chain(lb,.7);
    const ir=add(sx*EX,EY,on(sx*EX,EY,4),"iris",1),pu=add(sx*EX,EY,on(sx*EX,EY,5.5),"pupil",1);
    eyes.push({cx:sx*EX,cy:EY,ir,pu});
    const br=[];for(let i=0;i<=8;i++){const u=i/8,x=sx*EX+(-23+46*u),y=EY-27-Math.sin(u*Math.PI)*5;
      br.push(add(x,y,on(x,y,3),"brow",.9));}chain(br,.8);}
  const rg=[];for(let i=0;i<=6;i++){const y=EY+2+i*7.5;rg.push(add(0,y,on(0,y,1.5),"nose",.6));}chain(rg,.5);
  const MY=EY+80,MW=28,up=[],lo=[];
  for(let i=0;i<=12;i++){const u=i/12,x=-MW+2*MW*u,bw=Math.sin(u*Math.PI);
    up.push(add(x,MY-bw*2.2,on(x,MY-bw*2.2,2.5),"lipT",.95));
    lo.push(add(x,MY+bw*2.6,on(x,MY+bw*2.6,2.5),"lipB",.95));}
  chain(up,.9);chain(lo,.9);

  const sp=document.createElement("canvas");sp.width=sp.height=32;
  {const s=sp.getContext("2d"),g=s.createRadialGradient(16,16,0,16,16,16);
   g.addColorStop(0,"rgba(255,255,255,1)");g.addColorStop(.28,"rgba(226,190,255,.85)");
   g.addColorStop(1,"rgba(168,85,247,0)");s.fillStyle=g;s.fillRect(0,0,32,32);}
  const surf=document.createElement("canvas"),fx=surf.getContext("2d");
  const soft=document.createElement("canvas"),sx2=soft.getContext("2d");
  let W2=0,H2=0,dpr=1;
  function size(){dpr=Math.min(devicePixelRatio||1,1.4);const r=cv.getBoundingClientRect();
    W2=Math.max(1,r.width);H2=Math.max(1,r.height);
    const px=v=>Math.max(1,Math.round(v));
    cv.width=px(W2*dpr);cv.height=px(H2*dpr);
    surf.width=soft.width=px(W2*dpr/2);surf.height=soft.height=px(H2*dpr/2);
    ctx.setTransform(dpr,0,0,dpr,0,0);}
  size();addEventListener("resize",size);
  if(window.ResizeObserver)new ResizeObserver(size).observe(cv);
  const LX=-.46,LY=-.60,LZ=.66;
  let yaw=0,pitch=0,irx=0,iry=0,blink=1,bt=-1,nb=performance.now()+2600;
  let speaking=false,energy=0,mouth=0,last=performance.now();
  const proj=new Array(pts.length);
  const shade=(d,b)=>[Math.min(255,120+135*d+b*60),Math.min(255,60+120*d+b*90),Math.min(255,170+85*d)];
  function frame(now){
    if(cv.offsetParent===null&&cv.id!=="gface"){last=now;return requestAnimationFrame(frame);}
    const dt=Math.min(now-last,50);last=now;const k=dt/16.67;
    const tx=(window.__faceTarget?.x)??0, ty=(window.__faceTarget?.y)??0;
    yaw+=(tx*.5-yaw)*.05*k;pitch+=(ty*.3-pitch)*.05*k;
    irx+=(tx*9-irx)*Math.min(1,.16*k);iry+=(ty*6-iry)*Math.min(1,.16*k);
    if(bt<0&&now>nb){bt=0;nb=now+2400+Math.random()*4000;}
    if(bt>=0){bt+=dt;const d=140;blink=bt<d/2?1-bt/(d/2):Math.min(1,(bt-d/2)/(d/2));if(bt>d){bt=-1;blink=1;}}
    const lvl=window.__voiceLevel?window.__voiceLevel():0;
    mouth+=((speaking?lvl:0)-mouth)*Math.min(1,.3*k);
    energy=Math.max(speaking?.45+lvl*.55:0,energy*Math.pow(.93,k));
    const cy=Math.cos(yaw+Math.sin(now/2600)*.02),sy=Math.sin(yaw+Math.sin(now/2600)*.02);
    const cp=Math.cos(pitch),sp2=Math.sin(pitch);
    const sc=Math.min(W2,H2)/405*(1+Math.sin(now/1400)*.012),FOC=820;
    for(let i=0;i<pts.length;i++){const p=pts[i];let x=p.x,y=p.y,z=p.z;
      if(p.c==="lipB")y+=mouth*19;if(p.c==="lipT")y-=mouth*4;
      const x1=x*cy+z*sy,z1=-x*sy+z*cy,y2=y*cp-z1*sp2,z2=y*sp2+z1*cp,d=FOC/(FOC-z2);
      proj[i]={x:W2/2+x1*d*sc,y:H2/2+y2*d*sc,z:z2,vx:x1,vy:y2,vz:z2};}
    for(const e of eyes)for(const id of[e.ir,e.pu]){pts[id].x=e.cx+irx;pts[id].y=e.cy+iry;}
    const hs=dpr/2;fx.setTransform(hs,0,0,hs,0,0);fx.clearRect(0,0,W2,H2);
    for(const t of tris){const a=proj[t[0]],b=proj[t[1]],c=proj[t[2]];
      const nz=(b.x-a.x)*(c.y-a.y)-(b.y-a.y)*(c.x-a.x);if(nz<=0)continue;
      const dep=((a.z+b.z+c.z)/3+150)/300;
      const ux=b.vx-a.vx,uy=b.vy-a.vy,uz=b.vz-a.vz,wx=c.vx-a.vx,wy=c.vy-a.vy,wz=c.vz-a.vz;
      let nx=uy*wz-uz*wy,ny=uz*wx-ux*wz,nzz=ux*wy-uy*wx;
      const nl=Math.hypot(nx,ny,nzz)||1;nx/=nl;ny/=nl;nzz/=nl;
      const dif=Math.max(0,nx*LX+ny*LY+nzz*LZ),rim=Math.pow(1-Math.min(1,Math.abs(nzz)),3);
      const rd=2*dif,s1=rd*nx-LX,s2=rd*ny-LY,s3=rd*nzz-LZ;
      const spc=Math.pow(Math.max(0,s3/(Math.hypot(s1,s2,s3)||1)),9);
      const al=(.006+Math.pow(dif,1.6)*.34+rim*.20+spc*.16)*(.45+dep*.75);
      if(al<.004)continue;const[r,g,bl]=shade(dep,energy*.4+rim*.35+spc*.55);
      fx.fillStyle=`rgba(${r},${g},${bl},${al.toFixed(4)})`;
      fx.beginPath();fx.moveTo(a.x,a.y);fx.lineTo(b.x,b.y);fx.lineTo(c.x,c.y);fx.closePath();fx.fill();}
    sx2.setTransform(1,0,0,1,0,0);sx2.clearRect(0,0,soft.width,soft.height);
    sx2.filter="blur(1.4px)";sx2.drawImage(surf,0,0);sx2.filter="none";
    ctx.setTransform(1,0,0,1,0,0);ctx.clearRect(0,0,cv.width,cv.height);
    ctx.setTransform(dpr,0,0,dpr,0,0);ctx.drawImage(soft,0,0,W2,H2);
    ctx.globalCompositeOperation="lighter";
    const eyeLine=proj[eyes[0].ir].y;
    for(let i=0;i<pts.length;i++){const p=pts[i],q=proj[i];
      if(p.c==="skull")continue;const dep=(q.z+150)/300;if(dep<.06)continue;
      let r=(.55+dep*1.05+energy*.6)*p.w,a=.10+dep*.42+energy*.18;
      if(p.c==="pupil"){r=2.3+energy*.6;a=1;}else if(p.c==="iris"){r=4.6;a=.9;}
      else if(p.c==="eye"||p.c==="brow")a=Math.min(1,a+.34);
      else if(p.c==="lipT"||p.c==="lipB")a=Math.min(1,a+.30+mouth*.28);
      else if(p.c==="nose")a=Math.min(1,a+.16);
      if((p.c==="eye"||p.c==="iris"||p.c==="pupil")&&blink<1){
        q.y=eyeLine+(q.y-eyeLine)*blink;a*=.22+.78*blink;}
      const s=r*3.6;ctx.globalAlpha=Math.max(0,Math.min(1,a));
      ctx.drawImage(sp,q.x-s/2,q.y-s/2,s,s);}
    ctx.globalAlpha=1;ctx.globalCompositeOperation="source-over";
    requestAnimationFrame(frame);
  }
  requestAnimationFrame(frame);
  return {setSpeaking(v){speaking=!!v;if(v)energy=1;}};
}

/* ════════ voice ════════ */
let audioEl=null,analyser=null,adata=null,actx=null;
window.__voiceLevel=()=>{if(!analyser)return 0;analyser.getByteFrequencyData(adata);
  let s=0,n=Math.min(adata.length,48);for(let i=0;i<n;i++)s+=adata[i];return Math.min(1,(s/n)/118);};
async function speak(text,faces){
  faces.forEach(f=>f&&f.setSpeaking(true));
  const done=()=>faces.forEach(f=>f&&f.setSpeaking(false));
  try{
    const r=await fetch("/ace/tts",{method:"POST",headers:{"Content-Type":"application/json"},
      body:JSON.stringify({text})});
    if(r.ok){
      const url=URL.createObjectURL(await r.blob());
      audioEl=new Audio(url);
      try{actx=actx||new(window.AudioContext||window.webkitAudioContext)();
        if(actx.state==="suspended")actx.resume();
        const src=actx.createMediaElementSource(audioEl);
        src.connect(actx.destination);           // speakers first — a broken analyser must not mute it
        analyser=actx.createAnalyser();analyser.fftSize=512;analyser.smoothingTimeConstant=.72;
        adata=new Uint8Array(analyser.frequencyBinCount);src.connect(analyser);}catch(e){analyser=null;}
      audioEl.onended=()=>{done();URL.revokeObjectURL(url);};
      audioEl.onerror=()=>{done();};
      await audioEl.play();return;
    }
  }catch(e){}
  const sy=window.speechSynthesis;
  if(sy){const u=new SpeechSynthesisUtterance(text);u.rate=1.02;u.onend=done;u.onerror=done;
    try{sy.speak(u);return;}catch(e){}}
  setTimeout(done,2600);
}

/* ════════ greeting ════════════════════════════════════════════ */
const GFACE = buildFace($("gface"));
const MINI  = buildFace($("miniface"));
window.__faceTarget = {x:0,y:0};
addEventListener("pointermove", e => {
  window.__faceTarget = {x:(e.clientX/innerWidth)*2-1, y:(e.clientY/innerHeight)*2-1};
}, {passive:true});

function type(el, text, speed=34){
  return new Promise(res=>{ el.innerHTML=""; let i=0;
    (function tick(){ if(i>=text.length) return res();
      el.innerHTML = text.slice(0,++i) + '<span style="opacity:.5">▌</span>';
      setTimeout(tick, speed); })();
  }).then(()=>{ el.innerHTML = text; });
}

async function greet(){
  const h = new Date().getHours();
  const part = h<12 ? "Good morning" : h<18 ? "Good afternoon" : "Good evening";
  await new Promise(r=>setTimeout(r,900));
  await type($("gl"), `${part}, <b>Sagar</b>.`, 46);
  await new Promise(r=>setTimeout(r,320));
  await type($("gs"), "You have a demo today — here is everything you need.", 22);
  ["ch1","ch2","ch3"].forEach((id,i)=>setTimeout(()=>$(id).classList.add("in"), 260*i));
  setTimeout(()=>$("ggo").classList.add("in"), 1000);
  speak(`${part}, Sagar. You have a demo today, covering user segmentation, the notification engine and the incentive engine. I have the technical documentation for all three — ask me anything.`, [GFACE,MINI]);
}
$("ggo").onclick = ()=>{ $("greet").classList.add("gone"); setTimeout(()=>$("greet").remove(), 1000); };
greet();

/* ════════ starfield ════════ */
(function(){ const c=$("sky"), x=c.getContext("2d"); let W,H,stars=[];
  function size(){ W=c.width=innerWidth; H=c.height=innerHeight;
    stars=Array.from({length:150},()=>({x:Math.random()*W,y:Math.random()*H,
      r:Math.random()*1.1+.2,a:Math.random()*.5+.1,p:Math.random()*6.3})); }
  size(); addEventListener("resize",size);
  (function f(t){ x.clearRect(0,0,W,H);
    for(const s of stars){ x.globalAlpha=s.a*(.6+.4*Math.sin(t/1400+s.p));
      x.fillStyle="#cbb6f5"; x.beginPath(); x.arc(s.x,s.y,s.r,0,6.283); x.fill(); }
    x.globalAlpha=1; requestAnimationFrame(f); })(0);
})();

/* ════════ the feature map ══════════════════════════════════════
   Not the general constellation. That one draws the whole knowledge graph and
   is unreadable at a glance; here there are ~20 nodes, so EVERY node carries a
   permanent label, the three features sit at the corners of a triangle with
   their own components orbiting them, and the cross-feature links are drawn
   thick with the integration named on the edge. You should be able to read the
   architecture off the screen without clicking anything. */
const COL = { seg:[233,213,255], notif:[125,211,252], incent:[134,239,172], shared:[203,191,229] };
const HUBPOS = { seg:[-285,20,25], notif:[285,20,-25], incent:[0,215,45] };

let G={nodes:[],edges:[]}, byId=new Map();
let yaw=.25, pitch=-.12, tYaw=.25, tPitch=-.12, zoom=1, hover=null, selected=null;
let fit=1, fitted=false, offX=0, offY=0;   // auto-scale + centre on the graph's own bbox
const BASE_YAW=.30, BASE_PITCH=-.14;       // the composed angle the map rests at
let userTurned=false;                      // a drag hands control over permanently
let drag=null, filter=null;
const gcv=$("graph"), gx=gcv.getContext("2d");
let GW=0,GH=0,GD=1;

function gsize(){ GD=Math.min(devicePixelRatio||1,1.5); GW=innerWidth; GH=innerHeight;
  gcv.width=Math.max(1,Math.round(GW*GD)); gcv.height=Math.max(1,Math.round(GH*GD));
  gx.setTransform(GD,0,0,GD,0,0); }
gsize(); addEventListener("resize",()=>{gsize();fitted=false;});

function layout(){
  const groups={};
  for(const n of G.nodes) (groups[n.group]=groups[n.group]||[]).push(n);
  for(const g in groups){
    const hub = groups[g].find(n=>n.hub);
    const kids = groups[g].filter(n=>!n.hub);
    const base = HUBPOS[g] || [0,-235,-170];      // shared: a flat band above
    if(hub){ [hub.x,hub.y,hub.z]=base; }
    // children on a tilted ring around their hub — reads as a system, not a blob
    kids.forEach((n,i)=>{
      const a = (i/kids.length)*6.283 + (g==="notif"?.6:g==="incent"?1.2:0);
      const R = g==="shared" ? 345 : 140, tilt = g==="shared" ? .06 : .40;
      n.x = base[0] + Math.cos(a)*R;
      n.y = base[1] + Math.sin(a)*R*tilt + (g==="shared"?0:20);
      n.z = base[2] + Math.sin(a)*R*.72;
    });
  }
}

async function loadGraph(){
  const d = await (await fetch("/demo/graph")).json();
  G.nodes = d.nodes; G.edges = d.edges; byId = new Map(G.nodes.map(n=>[n.id,n]));
  layout();
  const L=$("legend");
  L.innerHTML = Object.entries(d.groups).map(([k,v])=>
    `<span class="lg" data-g="${k}"><span class="dot" style="background:rgb(${COL[k].join(",")})"></span>${esc(v)}</span>`).join("");
  L.querySelectorAll(".lg").forEach(el=>el.onclick=()=>{
    filter = filter===el.dataset.g ? null : el.dataset.g;
    L.querySelectorAll(".lg").forEach(x=>x.classList.toggle("on", x.dataset.g===filter));
  });
}

gcv.addEventListener("pointerdown",e=>drag={x:e.clientX,y:e.clientY,yaw:tYaw,pitch:tPitch,moved:0});
addEventListener("dblclick",()=>{ userTurned=false; zoom=1; });   // double-click = recompose
addEventListener("pointerup",()=>{ if(drag&&drag.moved<5&&hover) select(hover); drag=null; });
addEventListener("pointermove",e=>{
  if(drag){ drag.moved+=Math.abs(e.movementX)+Math.abs(e.movementY);
    if(drag.moved>6) userTurned=true;
    tYaw=drag.yaw+(e.clientX-drag.x)*.006; tPitch=drag.pitch+(e.clientY-drag.y)*.004; }
  gcv._mx=e.clientX; gcv._my=e.clientY;
});
gcv.addEventListener("wheel",e=>{ e.preventDefault();
  zoom=Math.max(.45,Math.min(2.1, zoom*(e.deltaY>0?.92:1.08))); },{passive:false});

function select(n){
  selected=n;
  const links=G.edges.filter(e=>e.from===n.id||e.to===n.id);
  const rel=links.map(e=>{ const o=byId.get(e.from===n.id?e.to:e.from);
    return o?`<b>${esc(o.label)}</b><span style="color:#6f6689"> — ${esc(e.label)}</span>`:""; }).join("<br>");
  const c=COL[n.group]||COL.shared;
  $("detail").innerHTML =
    `<div class="k" style="color:rgb(${c.join(",")})">${esc(n.kind)} · ${esc(n.group)}</div>`+
    `<h3>${esc(n.label)}</h3><p>${esc(n.detail)}</p>`+
    (rel?`<div class="rel"><div style="font-size:10px;letter-spacing:.2em;text-transform:uppercase;color:#7e7595;margin-bottom:6px">connects to</div>${rel}</div>`:"");
  $("detail").classList.add("show");
}

function draw(now){
  now = now || 0;
  // Composition is done in SCREEN space, not by projecting a 3D scene.
  // A free 3D projection kept swinging the three hubs through each other and
  // pushing one off the bottom — which is exactly why the general
  // constellation is unreadable. Here each hub has a fixed home on screen and
  // z is used only for depth cues (size, glow, parallax), never for placement.
  const panelW = GW>980 ? 392 : 0;
  const L=40, T=96, Rr=GW-panelW-40, B=GH-46;
  const w=Rr-L, h=B-T;
  const HOME = { seg:[.21,.54], notif:[.79,.36], incent:[.50,.84], shared:[.50,.10] };
  const sway = Math.sin(now/5200)*0.010, sway2 = Math.sin(now/7100)*0.008;

  for(const n of G.nodes){
    const g = HOME[n.group] ? n.group : "shared";
    let fx, fy;
    if(n.hub){ [fx,fy] = HOME[g]; }
    else if(g==="shared"){
      const sib = G.nodes.filter(m=>m.group==="shared");
      const i = sib.indexOf(n);
      fx = .13 + (sib.length<2?.5:(i/(sib.length-1)))*.74;
      fy = HOME.shared[1] + (i%2?.052:0);
    } else {
      const sib = G.nodes.filter(m=>m.group===g && !m.hub);
      const i = sib.indexOf(n), a2 = (i/Math.max(1,sib.length))*6.283 + (g==="notif"?.7:g==="incent"?2.1:3.5);
      fx = HOME[g][0] + Math.cos(a2)*.135;
      fy = HOME[g][1] + Math.sin(a2)*.115;
    }
    // depth: a stable per-node value drives size/glow and a little parallax
    const dz = Math.sin((n.id.length*2.7) + (n.hub?0:1.7));
    n.dep = .45 + .45*(dz*.5+.5);
    n.sx = L + (fx + sway*dz) * w;
    n.sy = T + (fy + sway2*dz) * h;
    n.dim = filter && n.group!==filter ? .16 : 1;
  }

  let best=null,bd=32;
  if(gcv._mx!=null) for(const n of G.nodes){
    const dd=Math.hypot(n.sx-gcv._mx,n.sy-gcv._my); if(dd<bd){bd=dd;best=n;} }
  hover=best; gcv.style.cursor = hover?"pointer":"default";

  gx.setTransform(GD,0,0,GD,0,0); gx.clearRect(0,0,GW,GH);

  // soft cluster halos so the three systems read as systems
  for(const g of ["seg","notif","incent"]){
    const hub=G.nodes.find(n=>n.hub&&n.group===g); if(!hub)continue;
    const c=COL[g], rad=Math.min(w,h)*.19;
    const rg=gx.createRadialGradient(hub.sx,hub.sy,0,hub.sx,hub.sy,rad);
    rg.addColorStop(0,`rgba(${c.join(",")},${.075*hub.dim})`);
    rg.addColorStop(1,`rgba(${c.join(",")},0)`);
    gx.fillStyle=rg; gx.beginPath(); gx.arc(hub.sx,hub.sy,rad,0,6.283); gx.fill();
  }

  const taken=[];
  const fits=(x,y,bw,bh)=>{ for(const t of taken)
      if(x<t.x+t.w&&x+bw>t.x&&y<t.y+t.h&&y+bh>t.y) return false;
    taken.push({x,y,w:bw,h:bh}); return true; };

  // ---- edges ----
  for(const e of G.edges){
    const a2=byId.get(e.from), b2=byId.get(e.to); if(!a2||!b2) continue;
    const dim=Math.min(a2.dim,b2.dim);
    const lit=(selected&&(a2===selected||b2===selected))||(hover&&(a2===hover||b2===hover));
    const mx=(a2.sx+b2.sx)/2, my=(a2.sy+b2.sy)/2;
    const nx=-(b2.sy-a2.sy), ny=(b2.sx-a2.sx), nl=Math.hypot(nx,ny)||1;
    const bow=e.cross?70:14;
    const qx=mx+nx/nl*bow, qy=my+ny/nl*bow;
    gx.strokeStyle = e.cross ? `rgba(240,171,252,${(lit?.98:.62)*dim})`
                             : `rgba(150,120,215,${(lit?.85:.26)*dim})`;
    gx.lineWidth = e.cross?(lit?3.2:2.2):(lit?1.8:.9);
    gx.beginPath(); gx.moveTo(a2.sx,a2.sy); gx.quadraticCurveTo(qx,qy,b2.sx,b2.sy); gx.stroke();
    if(e.cross && dim>.5){
      const lx=(a2.sx+2*qx+b2.sx)/4, ly=(a2.sy+2*qy+b2.sy)/4;
      gx.font="600 11.5px ui-sans-serif,system-ui,sans-serif"; gx.textAlign="center";
      const bw=gx.measureText(e.label).width+18;
      if(fits(lx-bw/2,ly-13,bw,26)){
        gx.fillStyle="rgba(9,7,17,.92)";
        gx.beginPath(); gx.roundRect(lx-bw/2,ly-12,bw,23,11); gx.fill();
        gx.strokeStyle="rgba(240,171,252,.5)"; gx.lineWidth=1; gx.stroke();
        gx.fillStyle="#f0abfc"; gx.fillText(e.label,lx,ly+4);
      }
    }
  }

  // ---- nodes + labels ----
  const order=[...G.nodes].sort((p,q)=>p.dep-q.dep);
  for(const n of order.filter(n=>n.hub||n===hover||n===selected)
                 .concat(order.filter(n=>!(n.hub||n===hover||n===selected)))){
    const c=COL[n.group]||COL.shared, hot=(n===hover||n===selected);
    const r=(n.hub?16:6.5)*(.72+n.dep*.45)*(hot?1.3:1);
    const g2=gx.createRadialGradient(n.sx,n.sy,0,n.sx,n.sy,r*3.1);
    g2.addColorStop(0,`rgba(${c.join(",")},${(hot?1:.92)*n.dim})`);
    g2.addColorStop(.32,`rgba(${c.join(",")},${.3*n.dim})`);
    g2.addColorStop(1,`rgba(${c.join(",")},0)`);
    gx.fillStyle=g2; gx.beginPath(); gx.arc(n.sx,n.sy,r*3.1,0,6.283); gx.fill();
    gx.fillStyle=`rgba(255,255,255,${(hot?1:.9)*n.dim})`;
    gx.beginPath(); gx.arc(n.sx,n.sy,r*.4,0,6.283); gx.fill();

    gx.font=`${n.hub?"650 16px":"500 12px"} ui-sans-serif,system-ui,sans-serif`;
    gx.textAlign="center";
    const ly=n.sy+(n.hub?r*1.9+12:r*2.1+9);
    const tw=gx.measureText(n.label).width+13;
    if(!fits(n.sx-tw/2,ly-12,tw,20) && !(n.hub||hot)) continue;
    gx.fillStyle=`rgba(8,6,16,${.84*n.dim})`;
    gx.beginPath(); gx.roundRect(n.sx-tw/2,ly-11,tw,18,8); gx.fill();
    gx.fillStyle = n.hub?`rgba(255,255,255,${n.dim})`:`rgba(${c.join(",")},${(.72+n.dep*.28)*n.dim})`;
    gx.fillText(n.label,n.sx,ly+3);
  }
  requestAnimationFrame(draw);
}
loadGraph().then(()=>requestAnimationFrame(draw));

/* ════════ agent ════════ */
const SUGG=["How does the incentive engine test segment membership?",
            "How does a notification campaign resolve its audience?",
            "What do the three features share?",
            "What happens if the CDC pipeline falls behind?"];
$("qs").innerHTML = SUGG.map((s,i)=>`<button data-i="${i}">${esc(s.length>34?s.slice(0,32)+"…":s)}</button>`).join("");
$("qs").querySelectorAll("button").forEach(b=>b.onclick=()=>{ $("q").value=SUGG[b.dataset.i]; ask(); });
$("q").addEventListener("keydown",e=>{ if(e.key==="Enter"&&!e.shiftKey){ e.preventDefault(); ask(); }});

const md = t => esc(t)
  .replace(/`([^`]+)`/g,"<code>$1</code>")
  .replace(/\*\*([^*]+)\*\*/g,"<strong>$1</strong>")
  .replace(/^### (.+)$/gm,"<strong>$1</strong>")
  .replace(/\n\n/g,"<br><br>").replace(/\n/g,"<br>");

let busy=false;
async function ask(){
  const q=$("q").value.trim(); if(!q||busy) return;
  busy=true;
  const box=$("ans"); box.classList.add("show");
  box.innerHTML=`<span class="think">consulting the documentation<i></i><i></i><i></i></span>`;
  try{
    const r=await fetch("/demo/ask",{method:"POST",headers:{"Content-Type":"application/json"},
      body:JSON.stringify({q})});
    const d=await r.json();
    box.innerHTML=md(d.answer||"No answer.");
    if(d.answer && !d.degraded) speak(d.answer.replace(/[*`#_]/g,"").slice(0,700),[MINI,GFACE]);
  }catch(e){ box.innerHTML=`<span style="color:#fb7185">Couldn't reach ACE.</span>`; }
  busy=false;
}
