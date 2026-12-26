// The Windows app brings a player of its own, mpv, which shows the untouched file: 4K HEVC, HDR, and Dolby or DTS sound as it is.
// The Android app brings Google's ExoPlayer, which uses the device's own video chip for the same. What it can't play, the page still does.
// Both draw behind this page. Here they take the place of the browser's video, so everything else works without knowing.
type Loading = {url: string, start: number, pick?: {audio: number, sub: number}, subs?: string}
type AppNews = {version: string, state: "same" | "looking" | "loading" | "ready" | "failed", next?: string, percent?: number}
type Heard = {name: "update", data: AppNews} | {name: "loaded"} | {name: "ready"} | {name: "failed", data?: string} | {name: "gone"} | {name: "time-pos" | "duration" | "demuxer-cache-time" | "frame-drop-count" | "estimated-vf-fps" | "container-fps" | "screen-hz", data: number | null}
  | {name: "eof-reached" | "paused-for-cache" | "pause", data: boolean | null} | {name: "hwdec-current" | "audio-codec-name", data: string | null}
  | {name: "video-params", data: {w?: number, h?: number, gamma?: string, colormatrix?: string} | null} | {name: "video-target-params", data: {gamma?: string} | null} | {name: "audio-out-params", data: {format?: string, "channel-count"?: number} | null}
type OwnPlayer = {load(o: Loading): void, stop(): void, set(name: "pause" | "speed" | "volume" | "mute" | "time", value: number | boolean): void, on(tell: (h: Heard) => void): void,
  settings?: {list?: OwnSetting[], update?: AppNews}, update?(what: "look" | "install"): void, change?(name: string, value: OwnSetting["value"]): void}   // an older app has none
type OwnSetting = {name: string, group: string, title: string, sub: string, value: boolean | number | string, choices?: [boolean | number | string, string][], range?: [number, number], unit?: string}
const EXO = / BinjyApp\/\S+\+exo/.test(navigator.userAgent)
const OWN = EXO ? exoPlayer() : (window as {binjyPlayer?: OwnPlayer}).binjyPlayer
function exoPlayer(): OwnPlayer {
  const {ReactNativeWebView: app} = window as unknown as {ReactNativeWebView: {postMessage(what: string): void}}, say = (o: object) => app.postMessage("own?" + JSON.stringify(o))
  return {load: o => say({do: "load", ...o}), stop: () => say({do: "stop"}), set: (name, value) => say({do: "set", name, value: +value}), on: tell => { (window as {binjyHear?: typeof tell}).binjyHear = tell }}
}

/** The player's own settings, as the app lists them. They belong to this computer, not to the account. */
const ownList = (OWN?.settings?.list ?? []).map(s => ({...s}))
function ownSettings() {
  const set = (s: OwnSetting, value: OwnSetting["value"]) => OWN!.change?.(s.name, s.value = value)
  const control = (s: OwnSetting) => {
    if (typeof s.value === "boolean") return el("input", {type: "checkbox", role: "switch", checked: s.value, onchange: e => set(s, e.target.checked)})
    if (s.choices) return el("select", {className: "set", onchange: e => set(s, e.target.value)}, ...s.choices.map(([v, text]) => el("option", {value: String(v), selected: v === s.value}, text)))
    if (typeof s.value === "string") return el("input", {type: "color", className: "set", value: s.value, onchange: e => set(s, e.target.value)})
    const [min, max] = s.range ?? [0, 100], says = () => `${s.value}${s.unit ? (s.unit === "%" ? "" : " ") + s.unit : ""}`, shown = el("output", {}, says())
    return el("div", {className: "slide"}, el("input", {type: "range", min, max, value: s.value, oninput: e => { set(s, +e.target.value); shown.textContent = says() }}), shown)
  }
  return [...new Set(ownList.map(s => s.group))].flatMap(g => [el("h2", {}, g), group(...ownList.filter(s => s.group === g).map(s => option(s.title, s.sub, control(s))))])
}

/** The app's own version, and its button to get a newer one. */
let appNews = OWN?.settings?.update
function appLine() {
  const n = appNews
  if (!n) return []
  const says = {same: "This is the newest version", looking: "Looking for a new version…", loading: `Getting version ${n.next}… ${n.percent ?? 0}%`, ready: `Version ${n.next} is ready. It also installs when you close Binjy`, failed: "Couldn't look for a new version. Binjy tries again later"}
  const row = group(line({lead: pic("again"), title: n.state === "ready" ? "Restart to update" : `Binjy for Windows ${n.version}`, sub: says[n.state], onclick: n.state === "ready" ? () => OWN!.update?.("install") : n.state === "same" || n.state === "failed" ? () => OWN!.update?.("look") : null}))
  row.id = "app"
  return [row]
}

/** What the performance overlay says about it. */
let aboutOwn = () => ""
if (OWN) {
  const s = {src: "", time: 0, at: 0, length: NaN, paused: true, ready: 0, seeking: false, ended: false, error: null as {code: number, message?: string} | null, loaded: 0, rate: 1, usual: 1, volume: video.volume, muted: video.muted}
  const info: Record<string, any> = {}, say = (...names: string[]) => { for (const n of names) video.dispatchEvent(new Event(n)) }
  // It tells the time a few times a second. In between it runs on, so rooms stay in step.
  const now = () => s.ready >= 3 && !s.paused && !s.seeking && !s.ended ? Math.min(s.length || Infinity, s.time + Math.min(1, (performance.now() - s.at) / 1000) * s.rate) : s.time
  const props: PropertyDescriptorMap & ThisType<HTMLVideoElement> = {
    currentTime: {get: now, set(to: number) { if (!s.ready) return; s.time = Math.max(0, to); s.at = performance.now(); s.seeking = true; s.ended = false; OWN.set("time", s.time); say("seeking", "timeupdate") }},
    duration: {get: () => s.length}, paused: {get: () => s.paused}, ended: {get: () => s.ended}, seeking: {get: () => s.seeking}, readyState: {get: () => s.ready}, error: {get: () => s.error},
    videoWidth: {get: () => info["video-params"]?.w ?? 0}, videoHeight: {get: () => info["video-params"]?.h ?? 0},
    buffered: {get: () => ({length: s.ready ? 1 : 0, start: () => Math.min(s.time, now()), end: () => Math.max(s.loaded, now())})},
    playbackRate: {get: () => s.rate, set(to: number) { if (to === s.rate) return; s.time = now(); s.at = performance.now(); s.rate = to; OWN.set("speed", to); say("ratechange") }},
    defaultPlaybackRate: {get: () => s.usual, set(to: number) { s.usual = to }},
    volume: {get: () => s.volume, set(to: number) { s.volume = Math.max(0, Math.min(1, to)); OWN.set("volume", s.volume); say("volumechange") }},
    muted: {get: () => s.muted, set(to: boolean) { s.muted = to; OWN.set("mute", to); say("volumechange") }},
    play: {value() { if (EXO && document.hidden) return Promise.reject(new DOMException("The app is in the background", "AbortError")); if (!s.src) return Promise.reject(new DOMException("Nothing to play", "NotSupportedError")); if (s.ended) this.currentTime = 0; if (s.paused) { s.at = performance.now(); s.paused = false; OWN.set("pause", false); say("play"); if (s.ready >= 3) say("playing") } return Promise.resolve() }},
    pause: {value() { if (s.paused) return; s.time = now(); s.paused = true; OWN.set("pause", true); say("pause") }},
    // The page lets go of a video by emptying it.
    load: {value() { if (s.src) OWN.stop(); Object.assign(s, {src: "", time: 0, length: NaN, paused: true, ready: 0, seeking: false, ended: false, error: null, loaded: 0}); say("emptied") }},
    getVideoPlaybackQuality: {value: () => null},
    // The page draws subtitles that are files of their own. They follow the clock, because no picture passes through here.
    requestVideoFrameCallback: {value(tell: VideoFrameRequestCallback) {
      const id = ++frames, look = () => {
        if (id !== frames) return
        if (s.ready < 2 || now() === drawn) return void setTimeout(look, 40)
        drawn = now(); tell(performance.now(), {mediaTime: drawn, width: this.videoWidth, height: this.videoHeight, expectedDisplayTime: performance.now(), presentationTime: performance.now(), presentedFrames: id})
      }
      setTimeout(look, 40)
      return id
    }},
    cancelVideoFrameCallback: {value() { frames++ }},
  }
  let frames = 0, drawn = -1
  for (const p of Object.values(props)) p.configurable = true
  useOwn = on => {
    if (on === own) return
    own = on; drawn = -1
    if (on) {
      s.volume = video.volume; s.muted = video.muted; s.usual = video.defaultPlaybackRate
      Object.defineProperties(video, props); document.documentElement.dataset.own = ""
      OWN.set("volume", s.volume); OWN.set("mute", s.muted)
    } else {
      for (const name in props) delete (video as unknown as Record<string, unknown>)[name]
      delete document.documentElement.dataset.own
      Object.assign(video, {volume: s.volume, muted: s.muted, defaultPlaybackRate: s.usual})
    }
  }
  useOwn(true)
  if (EXO) {   // full screen the browser's way would put a black page of its own over the film
    let full = false
    const go = async (on: boolean) => { if (full !== on) { full = on; document.dispatchEvent(new Event("fullscreenchange")) } }
    Object.defineProperty(document, "fullscreenElement", {get: () => full ? box : null})
    box.requestFullscreen = () => go(true); document.exitFullscreen = () => go(false)
  }
  playOwn = o => {
    Object.assign(s, {src: o.url, time: o.start, at: performance.now(), length: NaN, ready: 0, seeking: false, ended: false, error: null, loaded: 0, rate: s.usual})
    OWN.set("speed", s.rate); OWN.set("pause", s.paused); OWN.load(o); say("loadstart")
  }
  OWN.on(h => {
    if (h.name === "update") {
      if (h.data.state === "ready" && appNews?.state !== "ready" && !document.body.classList.contains("watching")) toast(`Binjy ${h.data.next} is ready. It installs when you close the app.`)
      appNews = h.data
      return document.getElementById("app")?.replaceWith(...appLine())
    }
    if (h.name === "gone" || h.name === "failed") { if (s.src) { s.error = {code: h.name === "failed" && h.data?.startsWith("network") ? 2 : 4, message: h.name === "failed" ? h.data : ""}; s.ready = 0; say("error") } return }
    if (!s.src) return
    if (h.name === "pause") { if (!s.paused) { s.time = now(); s.paused = true; say("pause") } return }   // another app took the sound
    if (h.name === "loaded") { s.ready = Math.max(s.ready, 1); return say("durationchange", "loadedmetadata") }
    if (h.name === "ready") {   // the picture for this moment is there, at the start or after a skip
      const skipped = s.seeking
      s.ready = 4; s.seeking = false; s.at = performance.now(); say("canplay")
      if (skipped) say("seeked")
      return s.paused ? undefined : say("playing")
    }
    info[h.name] = h.data
    if (h.name === "time-pos" && h.data !== null && !s.seeking) { s.time = h.data; s.at = performance.now(); say("timeupdate") }
    if (h.name === "duration" && h.data) { s.length = h.data; if (s.ready) say("durationchange") }
    if (h.name === "demuxer-cache-time") s.loaded = h.data ?? 0
    if (h.name === "paused-for-cache" && s.ready >= 2) { s.time = now(); s.at = performance.now(); s.ready = h.data ? 2 : 4; if (!s.paused) say(...(h.data ? ["waiting"] : ["canplay", "playing"])) }
    if (h.name === "eof-reached" && h.data && !s.ended) { s.time = s.length || s.time; s.ended = s.paused = true; say("timeupdate", "pause", "ended") }
  })
  aboutOwn = () => {
    const hdr = (g?: string) => g === "pq" || g === "hlg", film = hdr(info["video-params"]?.gamma), out = hdr(info["video-target-params"]?.gamma), sound = info["audio-out-params"], codec = info["audio-codec-name"]
    const kind = info["video-params"]?.colormatrix === "dolbyvision" ? "Dolby Vision" : film ? "HDR" : ""
    const fps = Math.round(info["estimated-vf-fps"] ?? info["container-fps"] ?? 0)
    return [`${fps ? `${fps} frames a second, ` : ""}${info["frame-drop-count"] ?? 0} dropped${fps ? "" : " frames"}`, info["screen-hz"] ? `Screen at ${info["screen-hz"]} Hz` : "", `${Math.max(0, s.loaded - now()).toFixed(0)} s loaded ahead`,
      kind && (out ? kind + ", sent to the screen as HDR" : kind + ", fitted to a normal screen"), codec ? `${codec.replace(/^mp4a.*/, "aac").replace(/^vnd\./, "").toUpperCase()} sound, ${/^spdif/.test(sound?.format ?? "") ? "sent to the receiver as it is" : `${sound?.["channel-count"] ?? "?"} channels`}` : "",
      EXO ? "ExoPlayer" : `mpv, ${info["hwdec-current"] && info["hwdec-current"] !== "no" ? "on the graphics card" : "on the processor"}`].filter(Boolean).join("\n")
  }
}
