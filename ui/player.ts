// The player. ui.js loads before this, room.js after it.
const video = document.getElementById("video") as HTMLVideoElement
let room: Room | null = null   // the watch-together room this page is in, kept by room.js
// ---------- what this browser can do
// Asked once. The media server then sends the file as it is, or copies the picture, instead of converting it.
const CAN = (() => {
  const Source = window.ManagedMediaSource ?? window.MediaSource
  const both = (type: string) => video.canPlayType(type) === "probably" && !!Source?.isTypeSupported(type)
  const picture: Record<string, string> = {"h264-10": "avc1.6e0028", hevc: "hvc1.1.6.L120.90", "hevc-10": "hvc1.2.4.L153.B0", av1: "av01.0.08M.08", vp9: "vp09.00.10.08"}
  const sound: Record<string, string> = {opus: "opus", flac: "flac", ac3: "ac-3", eac3: "ec-3"}
  const mkv: Record<string, string> = {h264: "avc1.640028, mp4a.40.2", hevc: "hvc1.1.6.L120.90, mp4a.40.2", av1: "av01.0.08M.08, opus", vp9: "vp09.00.10.08, opus"}
  return [...Object.keys(picture).filter(k => both(`video/mp4; codecs="${picture[k]}"`)), ...Object.keys(sound).filter(k => both(`audio/mp4; codecs="${sound[k]}"`)),
    ...Object.keys(mkv).filter(k => video.canPlayType(`video/x-matroska; codecs="${mkv[k]}"`) === "probably").map(k => "mkv:" + k), ...(ENGINE ? ["engine"] : [])]
})()
// iPhones show only the bare video in full screen, so subtitles have to be part of the picture there.
const DRAWS = !!document.fullscreenEnabled && !!window.OffscreenCanvas && !!window.WebAssembly && "requestVideoFrameCallback" in video
const HOW: Record<string, string> = {original: "Original", copy: "Copied", convert: "Converted"}

let spare = ""   // what Android's own player couldn't show, so the page does
const ask = (source: Source, plain?: boolean) => api<Play>(source.room ? "/api/room/play" : "/api/play", {...source, quality: prefs.quality || 0, ...(plain ? {} : {can: !OWN || EXO && spare === JSON.stringify(source) ? CAN : [...CAN, "everything", ...(EXO ? ["simple subtitles"] : [])], draw: DRAWS})})
// Whether the app's own player shows it. The one on Android only takes originals.
const byApp = (p: Play) => !!OWN && (!EXO || !!p.pick)

// ---------- straight from the media server
// Video comes from the person's own Plex, Jellyfin, Emby or Silo when this browser can get to it, and otherwise through Binjy.
const reached = new Map<string, Promise<boolean>>()
// Something in between can be wrong for a moment, so a server that couldn't be used directly gets another chance later.
const roundabout = (address: string) => { const {origin} = new URL(address), no = Promise.resolve(false); reached.set(origin, no); setTimeout(() => { if (reached.get(origin) === no) reached.delete(origin) }, 600000) }
function reachable(address: string, app = false) {
  const {origin, protocol} = new URL(address)
  if (app) return reached.get(origin) ?? Promise.resolve(true)   // not a browser, so it just tries
  if (location.protocol === "https:" && protocol !== "https:") return Promise.resolve(false)   // browsers refuse to mix the two
  if (!reached.has(origin)) reached.set(origin, fetch(origin, {mode: "no-cors", cache: "no-store", credentials: "omit", signal: AbortSignal.timeout(4000)}).then(() => true, () => false))
  return reached.get(origin)!
}

// The media server remembers where its own people are, so any other app of theirs goes on from there.
const place = () => ({at: video.currentTime, length: Number.isFinite(video.duration) ? video.duration : 0, paused: video.paused})
const tell = () => play && api("/api/ping/" + play.play, place()).catch(() => {})
const forget = (p?: Play | null, at: object = {}) => p && fetch("/api/stop/" + p.play, {method: "POST", keepalive: true, headers: {"Content-Type": "application/json"}, body: JSON.stringify(at)}).catch(() => {})

// Opens a file for our own engine, already at the place where it will start.
const openIt = async (p: Play, at: number) => { const f = await openFile(new URL(p.direct && await reachable(p.direct, byApp(p)) ? p.direct : p.url, location.href).href, p.sound!.track, at, p.sound!.codec, p.inside); f.ready(at).catch(() => {}); return f }

// Settles how a title will play while its page is still being read, so pressing Play starts it at once.
// It only asks: the server doesn't open or convert anything until the player does.
let ready: {key: string, made: number, answer: Promise<Play | null>} | null = null
function prepare(source: Source, at = 0) {
  unprepare()
  ready = {key: JSON.stringify(source), made: performance.now(), answer: ask(source).then(p => { if (p.sound) (p.file = openIt(p, at)).catch(() => {}); else if (p.direct) reachable(p.direct, byApp(p)); return p }).catch(() => null)}
}
function unprepare() { ready?.answer.then(p => { p?.file?.then(f => f.close(), () => {}); forget(p) }); ready = null }
function take(source: Source) {
  if (!ready || ready.key !== JSON.stringify(source) || performance.now() - ready.made > 180000) return null
  const {answer} = ready
  ready = null
  return answer
}

// ---------- player
let hls: Hls | null = null, engine: {stop(): void} | null = null, play: Play | null = null, pinger: number | undefined, session = 0, watching: {item: Item, source: Source} | null = null, drawing: {stop(): void, pen?: Pen} | null = null, pressed = 0
async function openPlayer(title: string, source: Source, start = 0, item?: Item) {
  const answer = take(source)
  pressed = performance.now()
  closePlayer(true)
  watching = item ? {item, source} : null
  box.hidden = false; box.classList.add("busy"); wake(); document.body.classList.add("watching"); $("what").textContent = title; $("name").textContent = item?.kind === "movie" ? item.title : title; $("people").textContent = ""
  $("facts").replaceChildren(...[item?.year, item?.rated].filter(Boolean).map(t => el("span", {}, String(t)))); dressBar()
  $("share").hidden = !room; $("seats").hidden = !room
  await begin(source, start, false, answer)
  if (!room) video.play().catch(() => {})
}
let failed = {key: "", at: 0}, own = false, playOwn = (_: Loading) => {}, useOwn = (_: boolean) => {}   // set by mpv.ts; own: the app's player has the picture now
let starting = 0   // where the video that's still loading will start
const whereNow = () => video.readyState ? video.currentTime : starting
const trouble = (e: Error) => ({route: e instanceof TypeError || /^HTTP|cut off/.test(e.message), hopeless: e.message === TOO_LARGE})
async function begin(source: Source, start: number, plain?: boolean, answer?: Promise<Play | null> | null) {
  const mine = session
  starting = start
  const p = await answer ?? await ask(source, plain)
  const direct = !!p.direct && await reachable(p.direct, byApp(p)), from = direct ? p.direct! : p.url
  if (mine !== session) { p.file?.then(f => f.close(), () => {}); return forget(p) }
  play = p; useOwn(byApp(p))
  if (p.why) toast(`Your media server didn't allow the original (${p.why}), so it is converting it.`)
  let retries = 3
  // What to do when it stops: the same once more, then around a connection that doesn't work, then a plain conversion that plays everywhere.
  const broken = (text: string, why: {route?: boolean, hopeless?: boolean} = {}) => {
    if (mine !== session || play !== p) return
    const at = whereNow() || start, on = !video.paused || !!video.error || video.readyState < 1   // a failure pauses by itself
    const key = JSON.stringify(source), before = failed.key === key && performance.now() - failed.at < 60000, went = video.readyState > 0
    failed = {key, at: performance.now()}
    const aside = own && EXO && !went && !why.route
    const again = !aside && (went || own) && !before && !why.hopeless   // mpv opens nearly everything, so it gets a second try even if it never started
    const around = !again && !aside && direct && (!!why.route || !!plain)
    if (aside) { spare = key; console.info("the page plays it instead:", video.error?.message) }
    if (!again && !around && !aside && plain) return playerFail(Error(text))
    if (around) roundabout(from)
    if (own && !again && !around && !aside) toast(`The original didn't open${video.error?.message ? ` (${video.error.message})` : ""}, so your server is converting it. Quality and HDR are lower.`)
    unload(); box.classList.add("busy"); pressed = performance.now()
    begin(source, at, again || around || aside ? plain : true).then(() => { if (!room && on) video.play().catch(() => {}) }).catch(playerFail)
  }
  p.broken = broken
  video.onerror = () => { if ((own || video.getAttribute("src")) && !hls) (own && EXO ? Promise.resolve(video.error?.code !== 2) : arrives()).then(ok => broken("This browser can't play the video.", {route: !ok})) }
  // Whether the file can be fetched at all, or only can't be shown. Only the first is a reason to go around.
  const arrives = () => fetch(from, {headers: {Range: "bytes=0-0"}, cache: "no-store", signal: AbortSignal.timeout(5000)}).then(r => { r.body?.cancel(); return r.ok }, () => false)
  let words: Words | undefined
  if (own) {
    const whole = (path: string) => new URL(path, location.href).href
    playOwn({url: whole(from), start, pick: p.pick, subs: p.subs ? whole(`/play/${p.play}/-/subs`) : undefined})
  } else if (p.sound) {
    try {
      const file = await (p.file ?? openIt(p, start))
      if (mine !== session || play !== p) return file.close()
      const run = await runFile(video, file, start, e => broken("The video stopped loading. Go back and try again.", trouble(e)))
      if (mine !== session || play !== p) return run.stop()
      engine = run; words = file.words
    } catch (e) { console.warn("engine", e); return broken("This browser can't play the video.", trouble(e as Error)) }
  } else if (p.hls && window.Hls?.isSupported()) {
    // The media server's sign-in is in the address, but its playlists don't always repeat it.
    const [name, pass] = direct ? [...new URL(from).searchParams].find(([k]) => k === "X-Plex-Token" || k === "ApiKey" || k === "api_key") ?? [] : []
    const xhrSetup = name && ((x: XMLHttpRequest, url: string) => {
      const at = new URL(url)
      if (at.origin === new URL(from).origin && !at.searchParams.has(name)) { at.searchParams.set(name, pass!); x.open("GET", at.href, true) }
    })
    hls = new Hls({...(xhrSetup && {xhrSetup}), startPosition: start, startFragPrefetch: true, maxBufferLength: 60, maxMaxBufferLength: 120, backBufferLength: 60, manifestLoadingTimeOut: 60000, fragLoadingTimeOut: 60000})
    hls.on(Hls.Events.ERROR, (_, e) => {
      if (!e.fatal || !hls) return
      if (direct && video.readyState < 1 || e.details === Hls.ErrorDetails.MANIFEST_INCOMPATIBLE_CODECS_ERROR || e.details === Hls.ErrorDetails.BUFFER_ADD_CODEC_ERROR || !retries--) return broken("The video stopped loading. Go back and try again.", {route: e.type === Hls.ErrorTypes.NETWORK_ERROR})
      e.type === Hls.ErrorTypes.MEDIA_ERROR ? hls.recoverMediaError() : hls.startLoad()
    })
    hls.loadSource(from); hls.attachMedia(video)
  } else {
    video.src = from
    if (start) video.addEventListener("loadedmetadata", () => { if (play === p) video.currentTime = start }, {once: true})
  }
  video.addEventListener("playing", () => {
    if (play === p) $("how").textContent = `${HOW[p.how] ?? ""}, ${((performance.now() - pressed) / 1000).toFixed(1)} s to start${direct ? ", direct" : ""}`
    dressBar(); tell()
  }, {once: true})
  if (p.subs && (!own || EXO)) draws(p, words).catch(e => { console.warn("subtitles", e); if (play === p) broken("The subtitles couldn't be shown.") })
  pinger = setInterval(tell, 10000)
}
// Lets go of the video but stays in the player.
function unload() {
  const at = place()
  clearInterval(pinger); stay()
  drawing?.stop(); drawing = null
  hls?.destroy(); hls = null; engine?.stop(); engine = null
  video.onerror = null; video.removeAttribute("src"); video.load()
  forget(play, at); play = null; $("how").textContent = ""
}
function closePlayer(another?: boolean) {
  session++
  document.querySelector<HTMLDialogElement>("dialog.pop")?.close()
  const {at, length} = place()
  if (play && watching && length) onWatched?.(watching.item.id, at > length * .9 ? 0 : at)
  unload(); unprepare()
  if (!another) { together_ = ""; leading = false; speed = video.defaultPlaybackRate = 1 }
  box.hidden = true; document.body.classList.remove("watching"); if (!another && document.fullscreenElement) document.exitFullscreen().catch(() => {})
}

// ---------- subtitles, drawn over the video with their own fonts and positions
const LIB = new URL("/lib/jassub-2.5.39/", location.href).href   // the whole address, because a worker made below has none of its own
// Android's in-app browser never shows what a worker draws with WebGL or straight to the screen, so in the app the library has to do without both. The app's own test checks this.
const penWorker = async () => APP ? URL.createObjectURL(new Blob([(await (await fetch(LIB + "worker.js")).text()).replace(/"webgl2?"/g, '"none"').replaceAll("desynchronized:!0", "desynchronized:!1")], {type: "text/javascript"})) : LIB + "worker.js"
async function draws(p: Play, words?: Words) {
  const stopped = new AbortController()
  const mine: NonNullable<typeof drawing> = drawing = {stop() { stopped.abort(); this.pen?.destroy() }}
  const base = `/play/${p.play}/-/`, get = async (path: string) => {
    const r = await fetch(base + path, {signal: stopped.signal})
    if (!r.ok) throw Error("HTTP " + r.status)
    return r
  }
  const [{default: JASSUB}, r, workerUrl] = await Promise.all([import(LIB + "jassub.js") as Promise<{default: PenKind}>, words ? null : get("subs"), penWorker()])
  let text = "", shown = 0
  const update = async () => {
    const whole = text.slice(0, text.lastIndexOf("\n") + 1)   // never half a line
    if (whole.length === shown || !whole.includes("[Events]")) return
    shown = whole.length
    if (mine.pen) return mine.pen.renderer.setTrack(whole)
    const fonts = words ? await words.fonts() : (await (await get("fonts")).json() as string[]).map(n => new URL(`${base}font/${n}`, location.href).href)
    if (stopped.signal.aborted) return
    mine.pen = new JASSUB({video, subContent: whole, fonts, queryFonts: false, defaultFont: "liberation sans",
      availableFonts: {"liberation sans": LIB + "default.woff2"}, workerUrl, wasmUrl: LIB + "jassub-worker.wasm", modernWasmUrl: LIB + "jassub-worker-modern.wasm",
      wasmWorkerUrl: LIB + "jassub-worker.js", modernWasmWorkerUrl: LIB + "jassub-worker-modern.js"})
    await mine.pen.ready
  }
  if (words) {   // straight from the film, as far as it has been read
    let busy = false, more = true
    words.told = async () => {
      more = true
      if (busy || stopped.signal.aborted) return
      busy = true
      try { while (more && !stopped.signal.aborted) { more = false; text = words.text(); await update(); await new Promise(ok => setTimeout(ok, 700)) } } catch (e) { console.warn("subtitles", e) } finally { busy = false }
    }
    return words.told()
  }
  const reader = r!.body!.pipeThrough(new TextDecoderStream()).getReader()
  try {
    for (let last = 0; ;) {
      const {done, value} = await reader.read()
      if (done) break
      text += value
      if (!mine.pen || performance.now() - last > 1500) { await update(); last = performance.now() }
    }
    await update()
  } catch (e) { if (!stopped.signal.aborted) throw e }
}
// ---------- the next episode, outside of rooms
let onWatched: ((id: string, at: number) => void) | null = null   // lets the page underneath show the new place
let upNext: {go(): void, timer: number} | null = null
function stay() { if (upNext) { clearInterval(upNext.timer); upNext = null; $("people").textContent = "" } }
video.addEventListener("pause", tell)
video.addEventListener("ended", async () => {
  const mine = session, was = watching
  if (room || was?.item.kind !== "episode") return
  const {item, source} = was
  try {
    const {episodes} = await getItem(item.server, item.poster), n = episodes.findIndex(e => e.id === item.id), id = n >= 0 && episodes[n + 1]?.id
    const next = id && await getItem(item.server, id)
    if (!next || mine !== session || !video.ended) return
    // The same languages as in this one, also when they were chosen by hand.
    const like = (from: Track[], chosen: string | null | undefined, to: Track[]) => { const t = from.find(t => t.id === chosen); return t && (to.find(x => x.label === t.label) ?? to.find(x => x.lang === t.lang))?.id || null }
    const go = () => { openPlayer(titleOf(next), {server: next.server, id: next.id, audio: like(item.audio, source.audio, next.audio), sub: like(item.subs, source.sub, next.subs)}, 0, next).catch(playerFail) }
    let left = 10
    const show = () => $("people").replaceChildren(`Up next in ${left} s: ${titleOf(next)}`, el("button", {onclick: go}, "Play now"), el("button", {onclick: stay}, "Stay here"))
    stay(); show(); wake()
    upNext = {go, timer: setInterval(() => { if (--left) show(); else go() }, 1000)}
  } catch { toast("The next episode couldn't be found") }
})
const playerFail = (e: unknown) => { box.classList.remove("busy"); $("people").textContent = reason(e); wake() }
$("close").onclick = () => room ? backToLobby() : closePlayer()
addEventListener("pagehide", () => { leaveRoom(); closePlayer() })
addEventListener("pageshow", e => { if (e.persisted) route() })


// ---------- the player's own controls
const box = $("player"), seek = $("seek") as HTMLInputElement
let hiding: number | undefined, dragging = false
const volume = $("volume") as HTMLInputElement
const wake = () => {
  box.classList.remove("quiet"); clearTimeout(hiding)
  hiding = setTimeout(() => { if (!video.paused && !dragging && !topSheet()) box.classList.add("quiet") }, 3000)
}
// In a room these go to the room, and everyone's player follows it.
function toggle() {
  if (room) return roomToggle()
  if (upNext) return upNext.go()
  const go = video.paused
  go ? video.play().catch(() => {}) : video.pause()
  share({do: go ? "play" : "pause", at: video.currentTime})
}
const seekTo = (at: number) => { stay(); at = Math.max(0, Math.min(at, video.duration || 0)); if (room) return roomSeek(at); video.currentTime = at; share({do: "seek", at}) }
const skip = (s: number) => seekTo((room ? roomPlace() : video.currentTime) + s)
function screen_() {
  if (document.fullscreenElement) return document.exitFullscreen()
  // iPhones only let the video itself go full screen.
  return box.requestFullscreen ? box.requestFullscreen().catch(() => {}) : video.webkitEnterFullscreen?.()
}
const label = (id: string, name: Icon, text: string) => { $(id).replaceChildren(icon(name)); $(id).ariaLabel = $(id).title = text }
function draw() {
  const at = dragging ? +seek.value : video.currentTime, long = Number.isFinite(video.duration) ? video.duration : 0
  seek.max = String(long); if (!dragging) seek.value = String(at)
  const share = (t: number) => String(long ? Math.min(1, t / long) : 0)
  let got = 0
  for (let i = 0; i < video.buffered.length; i++) if (video.buffered.start(i) <= at + .5) got = video.buffered.end(i)
  seek.style.setProperty("--at", share(at)); seek.style.setProperty("--got", share(Math.max(at, got)))
  seek.setAttribute("aria-valuetext", clock(at))
  const ends = new Date(Date.now() + (long - at) / (video.playbackRate || 1) * 1000).toLocaleTimeString([], {hour: "numeric", minute: "2-digit"})
  $("time").replaceChildren(el("span", {}, `${clock(at)} / ${clock(long)}`), ...(long ? [el("span", {}, `Ends ${ends}`)] : []))
  const mark = watching?.item.marks?.find(m => at >= m.from && at < m.to - 3)   // titles kept from before this existed have none
  $("jump").hidden = !mark || !!room
  if (mark) { $("jump").textContent = mark.kind === "intro" ? "Skip intro" : "Skip credits"; $("jump").onclick = () => seekTo(mark.to) }
}
function state() {
  const still = room ? !roomGoing() : video.paused
  label("toggle", still ? "play" : "pause", still ? "Play" : "Pause")
  const silent = video.muted || !video.volume
  label("mute", silent ? "muted" : "sound", silent ? "Turn sound on" : "Turn sound off")
  volume.value = String(silent ? 0 : video.volume); volume.style.setProperty("--at", volume.value)
  wake()
}
for (const e of ["timeupdate", "durationchange", "seeking", "emptied"]) video.addEventListener(e, draw)
for (const e of ["play", "pause", "volumechange", "emptied"]) video.addEventListener(e, state)
for (const e of ["waiting", "seeking", "loadstart"]) video.addEventListener(e, () => box.classList.add("busy"))
for (const e of ["playing", "canplay", "seeked", "emptied", "error"]) video.addEventListener(e, () => box.classList.remove("busy"))
// ---------- volume, and the menus at the end of the bar
function quietly() { if (!video.volume) video.volume = 1; else video.muted = !video.muted }
video.volume = Math.min(1, Math.max(0, +(store.get("volume") ?? 1))) || 1
volume.oninput = () => { video.muted = false; video.volume = +volume.value; if (video.volume) store.set("volume", volume.value) }
volume.onchange = () => volume.blur()

type Choice = {title: string, sub?: string, on?: boolean, act: () => unknown}
function pop(title: string, choices: Choice[]) {
  // Part of the player, not on top of the page: Android's in-app browser doesn't show that in full screen.
  const menu = paper(title, group(...choices.map(c => el("button", {type: "button", ariaPressed: c.on === undefined ? null : String(c.on), onclick: () => { menu.close(); c.act() }},
    el("span", {}, el("b", {}, c.title), ...(c.sub ? [el("small", {}, c.sub)] : [])), ...(c.on ? [icon("check")] : [])))))
  menu.classList.add("pop"); box.append(menu); menu.show(); menu.addEventListener("close", wake); wake()
  const on = menu.querySelector<HTMLElement>("[aria-pressed=true]")
  on?.focus(); on?.scrollIntoView({block: "center"})
}
/** Goes on from the same moment with another soundtrack, other subtitles or another quality. */
async function change(tracks: Partial<Tracks> = {}) {
  const r = room, was = watching, still = video.paused && video.readyState > 0   // one that is still loading is about to play
  if (r?.is) return openPlayer(r.is.title, {room: r.me.room}, roomPlace()).then(follow).catch(playerFail)
  if (!was) return
  await openPlayer(titleOf(was.item), {...was.source, ...tracks}, whereNow(), was.item).catch(playerFail)
  if (still) video.pause()
}
const heardNow = () => { const i = watching?.item; return i?.audio.find(t => t.id === watching!.source.audio) ?? i?.audio.find(t => t.default) ?? i?.audio[0] }
const readNow = () => watching?.item.subs.find(t => t.id === watching!.source.sub)
const chaptersNow = () => { const all = watching?.item.chapters ?? []; return all.length > 1 ? all.map((c, n) => ({...c, title: c.title || `Chapter ${n + 1}`})) : [] }
const SPEEDS = [.5, .75, 1, 1.25, 1.5, 2]
const MENUS: Record<"audio" | "subs" | "chapters" | "quality" | "more", () => void> = {
  audio: () => pop("Audio", watching!.item.audio.map(t => ({title: t.label, on: t === heardNow(), act: () => t !== heardNow() && change({audio: t.id})}))),
  subs: () => pop("Subtitles", [{title: "Off", on: !readNow(), act: () => readNow() && change({sub: null})}, ...watching!.item.subs.map(t => ({title: t.label, on: t === readNow(), act: () => t !== readNow() && change({sub: t.id})}))]),
  chapters: () => { const all = chaptersNow(), now = all.findLast(c => c.at <= video.currentTime + .5); pop("Chapters", all.map(c => ({title: c.title, sub: clock(c.at), on: c === now, act: () => seekTo(c.at)}))) },
  quality: () => pop("Quality", QUALITY.map(([value, title]) => ({title, sub: QUALITIES[value], on: (prefs.quality || 0) === value, act: () => { if ((prefs.quality || 0) !== value) { setPref("quality", value); change() } }}))),
  more: () => pop("More", [
    ...(room ? [] : [{title: "Speed", sub: speed === 1 ? "Normal" : speed + "×", act: () => pop("Speed", SPEEDS.map(s => ({title: s === 1 ? "Normal" : s + "×", on: speed === s, act: () => { setSpeed(s); share({do: "rate", to: s}) }})))}]),
    {title: "Playback stats", sub: prefs.stats ? "On" : "Off", act: () => { setPref("stats", !prefs.stats); measure() }},
    ...(document.pictureInPictureEnabled && !APP && !OWN ? [{title: "Picture in picture", sub: "A small window on top of everything", act: () => (document.pictureInPictureElement ? document.exitPictureInPicture() : video.requestPictureInPicture()).catch(() => toast("That doesn't work with this video"))}] : []),
    ...(watching && !room ? [{title: "Watch together", sub: "Opens a room for this title", act: () => { const {item, source} = watching!; closePlayer(); together(item, {audio: source.audio ?? null, sub: source.sub ?? null}).catch(e => toast(reason(e))) }}] : []),
  ])}
const QUALITIES: Record<number, string> = {0: "The file as it is", 8000: "1080p, 8 Mbps", 4000: "720p, 4 Mbps", 1500: "480p, 1.5 Mbps"}
/** Shows what is chosen now, and leaves out what this title doesn't have. */
function dressBar() {
  const tool = (id: keyof typeof MENUS, name: Icon, about: string, text?: string, off = false) => { const b = $(id) as HTMLButtonElement; b.replaceChildren(icon(name), ...(text ? [el("span", {}, text)] : [])); b.ariaLabel = b.title = text ? `${about}: ${text}` : about; b.hidden = off; b.onclick = MENUS[id] }
  const i = watching?.item, chapters = chaptersNow()
  tool("audio", "activity", "Audio", heardNow()?.label, !i || !i.audio.length)
  tool("subs", "words", "Subtitles", readNow()?.label ?? "Off", !i || !i.subs.length)
  tool("chapters", "chapters", "Chapters", "Chapters", !chapters.length); $("chapters").ariaLabel = $("chapters").title = "Chapters"
  tool("quality", "settings", "Quality", play?.how === "convert" && !prefs.quality ? "Converted" : QUALITY.find(([v]) => v === (prefs.quality || 0))![1])   // what it is, not only what was asked for
  tool("more", "dots", "More"); drawDevices()
  drawMarks()
}
function drawMarks() {
  const long = Number.isFinite(video.duration) ? video.duration : 0
  $("marks").replaceChildren(...(long ? [...(watching?.item.marks ?? []).map(m => el("i", {className: "part", style: `left:${m.from / long * 100}%;width:${Math.max(0, Math.min(m.to, long) - m.from) / long * 100}%`})),
    ...chaptersNow().filter(c => c.at > 1 && c.at < long).map(c => el("i", {style: `left:${c.at / long * 100}%`}))] : []))
}
video.addEventListener("durationchange", drawMarks)
// Pointing at the line tells which moment and chapter that is.
$("line").addEventListener("pointermove", e => {
  const {left, width} = seek.getBoundingClientRect(), at = Math.max(0, Math.min(1, (e.clientX - left - 9) / (width - 18))) * (video.duration || 0), peek = $("peek")
  if (!Number.isFinite(at) || !at) return
  peek.hidden = false; peek.textContent = [chaptersNow().findLast(c => c.at <= at)?.title, clock(at)].filter(Boolean).join("  ")
  peek.style.left = Math.max(peek.offsetWidth / 2, Math.min(width - peek.offsetWidth / 2, e.clientX - left)) + "px"
})
for (const e of ["pointerleave", "pointerup", "pointercancel"]) $("line").addEventListener(e, () => { $("peek").hidden = true })
document.addEventListener("fullscreenchange", () => { if (!document.fullscreenElement) document.querySelector<HTMLDialogElement>("#player > dialog.pop")?.close(); label("full", document.fullscreenElement ? "small" : "full", document.fullscreenElement ? "Leave full screen" : "Full screen") })

// Whatever a browser forgets to say: a video that moves on isn't waiting.
let moved = 0
video.addEventListener("timeupdate", () => { if (!video.seeking && video.currentTime > moved && video.currentTime - moved < 1) box.classList.remove("busy"); moved = video.currentTime })
seek.oninput = () => { dragging = true; draw(); wake() }
seek.onchange = () => { dragging = false; seekTo(+seek.value); seek.blur() }
label("rewind", "rewind", "Back 10 seconds"); label("forward", "forward", "Forward 30 seconds"); label("full", "full", "Full screen"); label("close", "back", "Back"); state()
$("toggle").onclick = toggle; $("rewind").onclick = () => skip(-10); $("forward").onclick = () => skip(30); $("mute").onclick = quietly; $("full").onclick = screen_
// After a tap, let go of the button, so the space bar plays and pauses instead of pressing it again.
box.addEventListener("click", e => { if (e.target === box) topSheet()?.close(); if (e.detail) (document.activeElement as HTMLElement | null)?.blur() })
for (const e of ["pointermove", "focusin"]) box.addEventListener(e, wake)
// A finger on the picture shows or hides the controls, and twice near a side skips. A mouse click plays or pauses.
let tapped = -1e9, skipped = -1e9
video.addEventListener("pointerup", e => {
  if (e.pointerType === "mouse") return toggle()
  const now = performance.now(), again = now - tapped < 300, side = e.clientX / innerWidth
  tapped = now
  if (again && (side < .35 || side > .65)) { skipped = now; skip(side < .5 ? -10 : 10); return wake() }
  if (box.classList.contains("quiet")) wake(); else if (!video.paused) box.classList.add("quiet")
})
video.addEventListener("dblclick", () => { if (performance.now() - skipped > 500) screen_() })
type Shortcut = "play" | "back" | "ahead" | "full" | "mute" | "stats"
const SHORTCUTS: Record<Shortcut, {title: string, key: string, act: () => unknown}> = {
  play: {title: "Play or pause", key: " ", act: toggle}, back: {title: "Back 10 seconds", key: "ArrowLeft", act: () => skip(-10)}, ahead: {title: "Forward 30 seconds", key: "ArrowRight", act: () => skip(30)},
  full: {title: "Full screen", key: "f", act: screen_}, mute: {title: "Sound on or off", key: "m", act: quietly}, stats: {title: "Performance overlay", key: "i", act: () => { setPref("stats", !prefs.stats); measure() }}}
const shortcut = (k: Shortcut) => prefs.keys?.[k] ?? SHORTCUTS[k].key

// How playback is going, for whoever wants to know.
let counted = 0
function measure() {
  const stats = $("stats"), on = !!prefs.stats && !box.hidden && !!play
  stats.hidden = !on; stats.classList.toggle("fades", prefs.statsHide !== false)
  if (!on) return
  if (own) { stats.textContent = [$("how").textContent, video.videoWidth ? `${video.videoWidth} × ${video.videoHeight}` : "", aboutOwn()].filter(Boolean).join("\n"); return }
  const q = video.getVideoPlaybackQuality?.(), at = video.currentTime
  let ahead = 0
  for (let i = 0; i < video.buffered.length; i++) if (video.buffered.start(i) <= at + .1 && video.buffered.end(i) > at) ahead = video.buffered.end(i) - at
  const now = q?.totalVideoFrames ?? 0
  stats.textContent = [$("how").textContent, video.videoWidth ? `${video.videoWidth} × ${video.videoHeight}` : "", q ? `${Math.max(0, now - counted)} frames a second, ${q.droppedVideoFrames} dropped` : "", `${ahead.toFixed(0)} s loaded ahead`, engine ? "Binjy's own engine" : hls ? "In pieces from the server" : "The file itself"].filter(Boolean).join("\n")
  counted = now
}
setInterval(measure, 1000)
// Headset and lock screen buttons do the same as the ones on screen.
for (const [name, act] of [["play", toggle], ["pause", toggle], ["seekbackward", () => skip(-10)], ["seekforward", () => skip(30)]] as const) try { navigator.mediaSession?.setActionHandler(name, act) } catch {}
addEventListener("keydown", e => {
  if (e.key === "Escape" && !box.hidden && topSheet()?.closest("#player")) { e.preventDefault(); return topSheet()!.close() }
  if (box.hidden || topSheet() || e.ctrlKey || e.metaKey || e.altKey || e.target === seek || e.target === volume && WAYS[e.key]) return
  const own = (Object.keys(SHORTCUTS) as Shortcut[]).find(k => shortcut(k) === e.key), always: Record<string, () => unknown> = {MediaPlayPause: toggle, MediaRewind: () => skip(-10), MediaFastForward: () => skip(30), Escape: () => { if (!document.fullscreenElement) $("close").click() }}
  if (prefs.arrows && WAYS[e.key]) { e.preventDefault(); wake(); return steer(WAYS[e.key]) }
  if (e.key === " " && (e.target as Element).tagName === "BUTTON") return   // that presses the button
  const act = always[e.key] ?? (own && SHORTCUTS[own].act)
  if (act) { e.preventDefault(); act(); wake() }
})
