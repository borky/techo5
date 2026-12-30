# This fork

A fork of [HuskerMinion/techo5](https://github.com/HuskerMinion/techo5). Most of what is done here is
meant to go upstream; this file says what has not gone yet, what stays in this fork on purpose, and how
the branches are kept so that both stay easy to carry across upstream's releases.

This file lives on `develop` only. It is never part of a branch proposed upstream.

## Branches

`develop` includes upstream through `5cc27ade2` (`v1.6.91` at `63e8f8caf` plus post-release commits including Crown 6.18 DSI continuous-clock burst porches `#1344`, Crown 6.18 restart display patch `0141`, Mesa Panfrost linear-layout fix `#1364`, Lenovo Smart Display 8 `amber` `#1288`, add-on live voice `talk1` `#1276`, Now Playing marquee `#1313` & received-track starless `#1356`, slideshow caption fade-in, `apexcharts-card` & `techo5_fade`, custom Quiet Hours `#1379`, and ThinkSmart View ambient light `#1375`).
Stock volume curve, Residual echo suppressor and YouTube cast remain based on `243fb822` (with
YouTube cast also updated on `develop`). Resources, the video stop fix and the Resources reconnect
fix all come from upstream now.

- **`main`**: a mirror of upstream's `main`, nothing else. Never commit to it. Bring it up to date with
  `git fetch upstream && git merge --ff-only upstream/main && git push origin main`.
- **`develop`**: `main` plus every branch below merged in. This is what the devices here run. When
  `main` moves, merge `main` into `develop` (or rebuild it on a fresh `main` and merge the still-open
  branches again).
- **One branch per upstream pull request**, cut from `main`, never from `develop`: one feature or fix
  each, rebased on `main` before the pull request is opened or updated, author and committer
  `TECHO5 contributor <contributor@example.com>`, written to upstream's
  conventions (commit style, docs, CI checks for every build tag). Merged into `develop` too, so the
  devices get it before upstream takes it.
- **`fork/<name>`**: a feature kept in this fork on purpose. Cut from `main`, merged into `develop`,
  never proposed upstream. Each one has an entry under "Fork-only features" below.

Once upstream merges a pull request, `main` is fast-forwarded, the branch is deleted, and its entry
moves from "Waiting to go upstream" to "Merged upstream".

## Waiting to go upstream

- **Remove unused `viper` dependency** (`fix/remove-viper`, not yet proposed). Removes `spf13/viper`,
  the unused `--config` flag, `initConfig()` in `echod/internal/cli/echod/root.go`, and nine
  transitive modules (`afero`, `cast`, `fsnotify`, `gotenv`, `mapstructure`, `go-toml`, `yaml`,
  `conc`, `locafero`), saving ~655 KB raw (~248 KB compressed) on every binary. Reviewed by Claude
  Opus (no must-fix findings).

- **Home Assistant `/api/states` truncation fallback** (`fix/hass-states-truncation`, not yet
  proposed). Detects oversized REST replies past 8 MiB (`ErrReplyTooLarge`) in `lib/hass` instead of
  silently truncating with `io.LimitReader`, falls back to the websocket template in `domainStates`
  on both `ErrReplyTooLarge` and unreadable JSON, preserves `state` and finite JSON scalar/list
  attribute types safely under Home Assistant's `ImmutableSandboxedEnvironment` (guarding `Decimal`,
  `NaN`, and `Inf` and stripping `nil` attributes), and moves `dashboard/media.go` off raw
  `/api/states` onto `DomainStates("media_player", ...)`. Reviewed by Claude Opus; both must-fix
  findings (nil attribute handling in `haGroupable` and `Decimal`/`NaN`/`Inf` in `domainTemplate`)
  fixed and covered by tests.

- **CI tests, arm64 builds, ARM assembly and tool suites** (`ci/run-tests-and-arm64`, not yet
  proposed). Splits `.github/workflows/check.yml` into parallel `build`, `test` (matrix across all
  build tags), `arm-asm` (`ubuntu-24.04-arm` native arm64 + `qemu-arm` for `vec`, `memx`, `picscale`,
  and `vendorwake/sandbox`), `tools` (39 standalone Python suites with `device-tree-compiler` and
  `busybox-static` installed), and a final `check` rollup job so branch protection requiring `check`
  keeps working. Adds `arm64` build/vet for `dot,cannoli,brownie` and `dot,cannoli,churro`, ARMv7
  `go vet`, and job timeouts. Reviewed by Claude Opus; suggestions applied.

- **FFT mel spectrogram for openWakeWord** (`perf/oww-mel-fft`, not yet proposed). Replaces the
  embedded 1.09 MB `melspectrogram.tflite` dense 257×512 `CONV_2D` stage with a pure-Go
  `fft.NewReal(512)` STFT + centered 400-sample periodic Hann window + sparse 32-band Slaney mel
  filterbank (`echod/internal/lib/oww/mel.go`), keeping `assets/melspectrogram.tflite` on disk only
  as a test fixture so `tflite` golden/reference tests remain untouched. Cuts ~1.09 MB raw
  (~0.6 MB compressed) from every binary, runs in 31.5 µs / 0 allocs per step, and matches the
  reference model within 1.3×10⁻³ dB on chirps (0.0 dB on silence, 7.6×10⁻⁶ dB on impulse,
  3.9×10⁻⁴ across 1,440 embedding values on a synthetic chirp). Reviewed by Claude Opus; suggestions
  applied.

- **Stock volume curve** (`feat/stock-volume-curve`, not yet proposed). A switch, off by default, in
  Home Assistant and on the setup page, on the Echo Show 5 1st gen with its speaker tuning: each volume
  step goes into the tuning as hot as under Fire OS (its curve measured, and checked digitally against
  Fire OS's audio HAL, whose processing matches `lib/asp` within half a decibel). The usual curve stops
  about where Fire OS's step 15 is, so the same loudness needed a higher step and a flatter EQ bucket.
  Reviewed once; listened to on a device: as loud and full as Fire OS at the same step. Its setup page
  line is translated in every catalog (`web_speaker_stock_curve`), and the docs say Louder top volume
  does nothing while it is on. Across upstream updates, only the translation table typically needs
  recounting.

- **Residual echo suppressor** (`feat/residual-echo-suppressor`, not yet proposed). After the
  built-in echo canceller, each frequency is turned down by the echo the filter predicted there times
  how much of it usually leaks through (learned over two seconds), never more than 10 dB. Behind the
  switch **Microphone echo suppression** in Home Assistant, off by default. Offline on a recording
  from the Echo Show 5 1st gen it heard 7-8 wakes out of the same two minutes instead of 5, none on
  music alone; live it was not clearly better, so it waits for an A/B test with the switch. Reviewed,
  the findings fixed; committed under a neutral author. Rebased on the v1.6.58 pre-release, onto the
  filter upstream now keeps behind `filterSlot` (the Echo Dot 5th gen's cascade); the switch is also
  listed in `docs/setup.md`'s Microphone settings. A second review there: a new filter length (speaker
  to jack) starts the suppressor's learning over, and canceling turned off ends a run, so turning it
  back on fades from nothing stale. Run-ending and engine-change callers restart the suppressor
  alongside `resetStats`. Upstream's new near-voice levels for the Echo Dot 2 (#948) apply to the
  call's voice check. The check measures the filter's output before suppression or a fade, so it
  stays in time with the microphone and reference. Upstream's `louder` guard (`louder.fix`) also
  runs on the filter output before the suppressor's 40 ms overlap-add delay so it compares
  time-aligned frames and lets pass-through audio survive with unity gain. When a call uses WebRTC
  the suppressor is bypassed.

## Fork-only features

Each entry here says what the feature does, why it stays in this fork, how to turn it on, and which
files it touches, so it can be carried across upstream updates.

- **YouTube cast** (`fork/youtube-receiver`). The Show is listed in the YouTube app's Cast button,
  as a smart TV is, and a video sent to it plays full screen with its sound, from where the phone
  was; the phone's play, pause, seek, volume and queue reach it, and its progress bar follows the
  Show. Nothing but the phone and the Show is involved.
  - *How:* DIAL (the Show answers the app's SSDP search and serves its description and the YouTube
    app on the web port under `/ytcast/`), then YouTube's Lounge service (screen id, lounge token,
    the phone's pairing code registered, a bind session's long poll). YouTube now issues a
    secret with the screen id. The Show saves the pair privately and sends the secret when
    pairing and on the session requests. A Show with an old id but no secret gets a new pair
    the first time Cast runs after the update. Select it again in the phone's Cast list.
    A phone launch can shorten the wait after a connection failure, but not a rate limit
    or an authentication refusal. Video resolution runs on an isolated `resolveClient`
    (`DisableKeepAlives: true`, separate from Lounge's persistent connection) across a 4-client
    fallback (`IOS_PRODUCER`, `IOS`, `ANDROID`, `ANDROID_VR`), caching `visitorData` only on
    `OK` responses and clearing it on `LOGIN_REQUIRED`. The player takes separate MP4 picture and
    sound files first, then progressive muxed H.264/AAC MP4, then HLS if none are offered.
    Separate picture and sound use software decoding (`video/session.go`, `video/hw.go`); the
    hardware path takes one input. A new request cancels the last lookup; its late answer
    cannot replace or stop the new video. DIAL responses include `<link rel="run" href="run"/>`
    while running and `<additionalData><screenId>`, and Lounge handles queue updates (`addVideo`,
    `insertVideo`, `removeVideo`, `clearPlaylist`, `updatePlaylist`), `getPartyGamesMode`,
    `setAutoplayMode`, `setPlaylistMode`, `setSubtitlesTrack` and `nowPlaying` progress updates.
    The receiver logs only a local request number and fixed playability category codes rather
    than video ids, titles or raw reasons.
  - *Why fork-only:* the stream resolving is what yt-dlp does, and YouTube changes it: it needs
    fixing when it breaks (`resolve.go` names where to look), which upstream may not want to carry.
  - *Turn it on:* on the setup page, **Screen → YouTube cast** (or the **YouTube cast** switch in
    Home Assistant; off by default), and **Play videos** (Screen → Video), which the player needs as
    for `play_video`. The card has the same three as Home Assistant.
    **YouTube cast stops with the phone** (on by default) stops the video when the last phone
    disconnects; **YouTube cast forget phones** stops the cast and gives the screen a new id,
    unpairing every phone.
    The setup page reports a failed save without applying either switch or forgetting the phones.
    All three entities are readable but not changeable through the remote API (they live in
    `ytcast.json`, never in exported settings files).
    The phone sees the actual mute state. A raise respects Night volume, and moving the slider
    saves the level once it settles for two seconds or the last phone disconnects.
    A launch is taken only from an app (a web page's is refused), and the Show and the Spot only:
    not the Dot (no screen) nor the Panel (its player takes one address).
  - *Files:* `echod/internal/feature/ytcast/` (new; its switch and ids in its own file,
    `ytcast.json` in the state folder), `echod/internal/component/all/fork.go` and `fork_test.go`
    (new), and in `echod/internal/feature/video/` a second address for the sound (`Request.Audio`,
    `Decoding.Audio`: `api.go`, `args.go`, `feature.go`, `session.go`, `hw.go`, plus `args_audio_test.go` and
    `hw_test.go`), `PauseID` and `ResumeID` to hold only its own video (`feature.go`, `panel.go`,
    `feature_test.go`) and
    YouTube's stream addresses logged as their host alone and its files asked for in 4 MB parts
    (`url.go`, `args.go`, plus `url_youtube_test.go`); the setup page's card in
    `echod/internal/feature/setup/ytcast_show.go` and `ytcast_other.go` (new) and one line in
    `page.go`, its remote API read-only entries in `echod/internal/feature/remote/entities.go` and
    `kept_test.go`, and its words in `echod/internal/lib/locale/text_fork.go` (new, every language).
    Reviewed; the findings fixed in a separate commit.
  - *Limits:* "made for kids" and age-restricted videos are not handed out to that client; a phone
    that cast once stays paired through YouTube. The phone discovers it over IPv4 SSDP only, so an
    IPv6-only Wi-Fi never finds it. Tried on an Echo Show 5 1st gen (v1.6.70).

- **Standalone multi-user YouTube app & signed-in Cast** (on `develop`). Adds an optional,
  on-device native YouTube app for rectangular screen devices (Show 5/8, ThinkSmart, Skylight;
  excluded on Dot, Spot, and Panel via `//go:build !dot && !spot && !panel`) with multi-account
  YouTube TV OAuth QR sign-in, 1-tap profile switching, live search autocomplete + translucent
  bottom overlay keyboard, signed-in Lounge Cast binding (`obfuscatedGaiaId` + Bearer auth), and
  Phase 3 GPU 60 fps scrolling.
  - *How:*
    - *Auth & multi-user store (`echod/internal/feature/ytapp/`):* discovers YouTube TV's public
      OAuth client from `youtube.com/tv` `base-js` (with optional custom Google Cloud TV client
      ID/secret fallback on the setup page), runs OAuth 2.0 Device Authorization Grant (QR code +
      code at `google.com/device`), fetches display name / handle / avatar / `obfuscatedGaiaId`
      via TVHTML5 `youtubei/v1/account/accounts_list` (with `account_menu` fallback and automatic
      startup backfill for incomplete profiles), and stores profiles privately in `ytapp.json`
      (mode `0600`). Tokens, codes, GAIA IDs, search queries and video IDs never cross into logs.
    - *Signed-in Cast (`echod/internal/feature/ytcast/auth_fork.go`, `lounge.go`, `resolve.go`):*
      when the YouTube app is enabled and a profile is active, `ytcast` attaches `Authorization:
      Bearer` and `obfuscatedGaiaId` to Lounge sessions (re-binding on profile switch without
      stopping active playback) and tries authenticated `TVHTML5` stream resolution first before
      falling back to anonymous clients.
    - *Native UI, SmartTube-style AdBlock / SponsorBlock / DeArrow & Phase 3 GPU 60 fps scroll
      (`ytapp_*_fork.go`, `gpu_ytapp_fork.go`, `enhancements_fork.go`, `video_seek_drag_fork.go`):*
      toggled under **Settings → Connections** (off by default); adds a **YouTube** tab to the
      right-edge drawer when enabled. Features Home / Subscriptions / Playlists / History / Search
      tabs (with playlist drill-down + Play all, and full music/shorts/livestream lockup parsing),
      bounded 16:9 thumbnail + circular avatar LRU cache (`ytapp_pics_fork.go`, 120 imgs / 16 MB),
      live autocomplete suggestion chips over search results with a fully device-themed
      semi-transparent bottom overlay keyboard, 1-tap Profile Switcher (plus Guest mode and 2-tap
      remove), QR Add Account modal, left-edge-only exit swipe (middle swipes swallowed),
      presence/idle-dim + night awake hold while open, SmartTube-style **AdBlock** (feed/playlist
      ad container & sponsored-card pruning + stream ad-URL filter), privacy-preserving 4-char
      SHA-256 prefix **SponsorBlock** auto-skip (for both standalone app & Cast videos, with skip
      toast) and async **DeArrow** clean titles, all managed inside the YouTube app's modular
      scrollable Options menu (`ytapp_options_fork.go`, keeping Settings → Connections minimal),
      live horizontal drag-to-seek over fullscreen video, and Phase 3 60 fps Mali-T720 scrolling
      reusing `fxProgScroll` with a bucketed lazy viewport-first grid strip (`fxOwnerYTApp`).
  - *Why fork-only:* depends on YouTube TV's undocumented OAuth/InnerTube/autocomplete endpoints
    and fork-only `OP_FX_*` GPU scrolling.
  - *Turn it on:* on the device, **Settings → Connections → YouTube app** (or the setup page's
    YouTube card; off by default).
  - *Files:* new `echod/internal/feature/ytapp/`, `echod/internal/feature/ytcast/auth_fork.go`,
    `echod/internal/feature/display/ytapp_settings_fork.go`, `ytapp_settings_other_fork.go`,
    `ytapp_other_fork.go`, `ytapp_pics_fork.go`, `ytapp_sheet_fork.go`, `ytapp_draw_fork.go`,
    `ytapp_options_fork.go`, `gpu_ytapp_fork.go`, `video_seek_drag_fork.go`, `ytapp_test.go`,
    `echod/internal/feature/setup/ytapp_show_fork.go`, `ytapp_other_fork.go`; minimal hooks in
    `component/all/fork.go`, `ytcast/feature.go`, `lounge.go`, `play.go`, `resolve.go`,
    `display/display.go`, `render.go`, `cast.go`, `sheet.go`, `render_drawer.go`, `drawer.go`,
    `video.go`, `render_video.go`, `gpu_edge_fork.go`, `gpu_ui_fork.go`, `setup/ytcast_show.go`,
    and `locale/text_fork.go`.

- **GPU UI acceleration & display rendering speedups** (on `develop`). Uses `techo5-gpu`'s
  `OP_FX_*` shader engine (`OP_CAPS` v2/v3, `abi=2`) for 60 fps list scrolling, tab/section
  switching, frosted drawer/modal transitions, drawn dashboard scrolling, Echo Spot GPU UI,
  voice-turn visualizers, Glow/Flip/Sunrise clocks, linear NV12 video/cameras, and 30/60 fps
  weather animations, alongside live mid-gesture edge swipes and shared CPU/caching optimizations
  that benefit every Show, Spot and Panel target.
  - *How:*
    - *GPU v3 (`abi=2`) compositor & Go bridge (`tools/gpu/techo5-gpu.c`, `hardware/gpu/`,
      `hardware/screen/`):* GPU-agnostic `OP_CAPS` capability negotiation with a C-side declarative
      quirk table, compact 8-unit texture binding, 32 program slots, persistent video & layer
      slots, memfd surface pool with hole-punching (`surface_fork.go`, `budget_fork.go`),
      `FX_TEX_ROWS_ONLY`, one-shot items-to-texture flatten, video `SkipOverlay`, DRM page-flip
      timeout/dead latching, per-slot `PresentFX` refusal blacklisting (preserving `leaveGPU` on
      deferred canvas `PresentAhead` and `ENODEV`/`ErrClassGL`), helper-exit wake notification,
      idle shader pre-warming (`prewarmStep`), and Mesa `llvmpipe` CI gates
      (`gpu_gates_fork_test.go`).
    - *Unified layer runtime, Mode B overlays & Kawase blur freeze (`gpu_runtime_fork.go`,
      `gpu_overlay_fork.go`, `gpu_blur_fork.go`, `gpu_anim_touch_fork.go`):* premultiplied-alpha
      Mode B transparent overlay compositor (`fxProgOverlay`) covering headers, call bar, strips,
      dashboard running timers, notification/reminder/popup cards, update dialog and
      privacy/streaming dots across Settings, Drawer, YouTube, Dashboard, Pickers and Music Library
      (plus longer-listening key/tap support across Cue/Spot GPU turns and Mode B); v2/v3 live-page freeze (`t3`) +
      1/4-res Kawase blur (`t8`) for zero-CPU frosted Drawer, Thermostat sheet (`dashClimate`) and
      YouTube Options modal with capture-time static eligibility (`canvasStatic`, `canvasMin`) and
      crisp `forceHeader` privacy pills; atomic tap-zone + slide-animation publishing.
    - *Settings, Drawer, Echo Spot & Live edge-swipe opener/closer:* stable 512 px bucketed row
      strip (`t1`) with viewport-first lazy rendering and partial `y0..y1` `glTexSubImage2D`
      uploads, incremental rail/header updates in `t0`, Drawer slide-in/slide-out, and Echo Spot
      (`-tags spot`, `gpu_spot_fork.go`) Settings & Drawn Dashboard GPU scroll with circular arc
      scrollbar, press-only texture retention, CPU/GPU zone parity, and shader-animated Spot turn
      rims; `touch.Contacts` edge swipes open/close Drawer and Dashboard mid-gesture without
      waiting for finger lift.
    - *Dashboard, Turn Visualizers, Linear NV12 Video/Cameras, Pickers, Controls, Clocks &
      Weather:* 60 fps Drawn Dashboard (including clipped GPU weather particles with glass-drop
      refraction over lone full-screen and scrolling dashboard `picture-elements` cards), Pickers &
      Music Library; 60 fps Cue/EQ/Orb/Wave/Face,
      full-lifecycle Rainbow aura (`lib/rainbow/gpu_fork.go`), Sunrise halo and `notifyPulse`;
      linear NV12 software video (`video/nv12_sw_fork.go`) and zero-copy NV12 camera ring
      (`video/camera_nv12_fork.go`, 64-byte width alignment, dual-stream HW `vdec`, automatic BGRA
      fallback); 60 fps Volume HUD/slider, Light Color / Fan / Seekbar controls; 60 fps Slideshow
      crossfades, direct hole-punched GPU Radar loop and continuous weather particles without
      4-second stutter resets; Glow & 60 fps Flip clocks; opt-in live profiler (`gpu_prof_fork.go`,
      enabled by `/tmp/techo5-gpu-prof`, writing to bounded `0600` RAM log
      `/run/techo5/gpu-prof.log`, never `slog`/`techo5.log`).
    - *Pipelined Adaptive Backlight & shared CPU speedups:* steady backlight-lift frames on
      `fbdev` helpers use `PresentAhead` with Go brightness measurement while stepping frames stay
      synchronous; fixed-point blend/shadow helpers, 4-pixel unrolled `dimAll`/`blurUnder`, row
      and rail strip caches, and `pressRefused` skip wasted CPU redraws.
  - *Why fork-only:* uses fork-isolated `*_fork.go` GPU FX paths and `techo5-gpu` v3 protocol
    extensions while keeping upstream files lightly touched so merges remain straightforward.
  - *Turn it on:* automatic whenever `techo5-gpu` is active and supports `OP_FX_*`; older helpers,
    CPU-only boards, Dot and Panel fall back cleanly to the shared CPU path.
  - *Files:* `tools/gpu/techo5-gpu.c`; `echod/internal/hardware/gpu/` (`fx_fork.go`,
    `surface_fork.go`, `budget_fork.go`, `caps_fork_test.go`, `surface_fork_test.go`, `gpu.go`);
    `echod/internal/hardware/screen/` (`fx_fork.go`, `fx_other_fork.go`, `fx_fork_test.go`,
    `screen_gpu.go`, `screen_panel.go`); `echod/internal/hardware/vdec/vdec_fd_fork.go`;
    `echod/internal/feature/video/` (`nv12_sw_fork.go`, `nv12_sw_other_fork.go`,
    `nv12_sw_fork_test.go`, `camera_nv12_fork.go`, `camera_nv12_other_fork.go`,
    `camera_nv12_fork_test.go`, `camera_pipe_fork.go`, `camera_pipe_other_fork.go`,
    `hw_dual_audio_fork_test.go`); `echod/internal/feature/display/` (`gpu_*_fork.go`,
    `gpu_*_fork_test.go`, `perf_drawer_test.go`, plus minimal hooks across display/render files);
    `echod/internal/feature/home/slideshow_fork.go`; `echod/internal/lib/rainbow/gpu_fork.go` and
    `gpu_fork_test.go`. Reviewed across multi-round audits; tried on an Echo Show 8 1st gen.

- **Smooth 30 Hz perceptual auto-brightness & fractional PWM backlight** (on `develop`). Replaces
  coarse ambient-brightness steps with 30 Hz perceptual luminance easing and fractional PWM
  backlight stepping so automatic room-brightness adjustments glide smoothly without visible stair
  steps.
  - *Why fork-only:* committed directly on `develop` alongside the display responsiveness work
    (candidate to extract to an upstream PR branch later).
  - *Turn it on:* automatic whenever auto-brightness is enabled.
  - *Files:* `echod/internal/feature/display/autobright.go`, `autobright_test.go`,
    `echod/internal/hardware/screen/screen.go`, `backlight_top_test.go`.

- **Layered radar map & rain caching** (on `develop`). Splits radar background maps (`Ground`)
  from animated rain overlay frames with atomic generation/dimension capture across resizes and
  location changes, avoiding repeated full-frame re-compositing on both CPU and GPU radar views.
  - *Why fork-only:* committed on `develop` to pair with the GPU hole-punched radar compositor
    (candidate to extract upstream later).
  - *Turn it on:* automatic on the Weather Radar screen.
  - *Files:* `echod/internal/feature/home/radar.go`, `radar_look.go`, `radar_test.go`,
    `radar_look_test.go`, `size.go`, and `echod/internal/feature/display/gpu_media_fork.go`.

- **Native Home Assistant WebRTC live cameras** (on `develop`). Streams Home Assistant cameras
  directly over native WebRTC (Pion) with in-band audio and a zero-copy NV12 memfd ring for fast
  startup and smooth live playback, falling back automatically to legacy HLS/MJPEG with
  independent cooldowns.
  - *How:* negotiates WebRTC offer/answer and trickle ICE over the Home Assistant WebSocket API
    (`lib/hass/camera_webrtc_fork.go`, with bounded candidate metadata and sanitized error codes);
    receives RTP H.264 with a 2 MiB UDP socket receive buffer (`SO_RCVBUFFORCE`), aggressive NACK
    (15 ms / 1024 log), 512-packet / 150 ms reorder window, batch-ordered IDR loss recovery, and
    automatic Wi-Fi UDP IDR burst-loss detection with active ICE-TCP retry (cached 30 min); parses
    H.264 SPS dimensions and VUI color flags (BT.709/BT.601, full/limited) for resolution-adaptive
    ffmpeg decoding (up to DCI 4K full-screen / 1080p multi-tile, native NV12 output up to
    1280×800) into generation-checked `TryRLock` NV12 display leases; routes in-band audio through
    per-view-generation ownership in `camera_sound.go` and buffers complete stderr lines in
    `video/proc.go` so fragmented URLs cannot leak credentials.
  - *Why fork-only:* adds the Pion WebRTC dependency and fork-isolated NV12 camera ring on
    `develop`.
  - *Turn it on:* automatic for Home Assistant cameras supporting native WebRTC on Show/Spot
    builds (compiled out on Dot/Panel via build tags); falls back to HLS/MJPEG if unavailable.
  - *Files:* `echod/go.mod`, `echod/go.sum`, `echod/internal/lib/hass/camera_webrtc_fork.go`,
    `camera_webrtc_fork_test.go`, `browse.go`; `echod/internal/feature/home/camera_webrtc_fork.go`,
    `camera_webrtc_other_fork.go`, `camera_webrtc_fork_test.go`, `camera_webrtc_nv12_fork_test.go`,
    `webrtc_h264_fork.go`, `webrtc_ts_fork.go`, `webrtc_udpbuf_fork.go`,
    `webrtc_udpbuf_linux_fork.go`, `webrtc_udpbuf_other_fork.go`, `camera.go`, `camera_sound.go`,
    `camera_stream.go`, `camera_stream_test.go`, `home.go`; `echod/internal/feature/video/camera.go`,
    `camera_nv12_fork.go`, `camera_pipe_fork.go`, `proc.go`; `echod/internal/feature/media/overlay.go`,
    `overlay_discard_fork_test.go`. Reviewed across 4 rounds; tried on an Echo Show 8 1st gen (2K
    streams smooth; 4K software decode still skips occasional frames).

- **eMMC flash-life wear reduction** (on `develop`). Cuts avoidable daily flash writes across
  logging, Home Assistant OAuth, Sendspin, config saves, and idle alarm heartbeats to prolong
  internal eMMC life.
  - *How:*
    - Selective `logd` fallback filtering keeps routine high-frequency info lines (touch except
      update dismissals, echo cancellation running/idle, mic leveler ended, per-minute presence
      pass-over) in the live RAM log, Home Assistant stream, recent buffer and logcat without
      writing to persistent `techo5.log`; `presence` rolls worth-logging pass-over minutes into a
      15-minute persistent summary; `ytcast` deduplicates unchanged `loungeStatus`; opt-in
      `gpu-prof` writes to bounded `0600` RAM `/run/techo5/gpu-prof.log`.
    - Home Assistant OAuth renews short-lived access tokens in RAM and persists `hass.json` only on
      refresh-token rotation (with failed-save retry, parent-dir `fsync`, `Close()` serialization,
      and preserved admin status).
    - Sendspin coalesces `used()` and timestamp-only `SpokeEncrypted()` updates into a single
      store-wide transaction capped at once per 24 h (`seenRefresh`), retrying failed security
      saves immediately and guarding against unset 1970 clocks.
    - `config.Store` verifies serialized bytes against the regular `0600` `state.json` on disk
      before skipping no-op rewrites and adds `UpdateImmediate` bypassing `HoldWrites()`;
      `metrics/flash.go` emits a bounded lock-free warning if persisting `/run/techo5/flash-trimmed`
      fails.
    - Alarm `alive` 10-minute heartbeats are suppressed only when idle (no enabled local alarms,
      reminders, snoozes, or configured HA helpers); `KeepAlive` adds parent-dir `fsync`; durable
      atomic `ArmedAt`/`ArmedSince`/`HelperArmedSince` bounds in `state.json` plus
      `processedAt`-capped checkpoints and timezone/clock-step-safe `due()`/`overdue()`/`away()`
      preserve power-cut recovery accuracy without changing `config.Alarm`'s struct layout.
  - *Why fork-only:* committed on `develop` as an integrated wear-reduction pass (individual parts
    can be extracted into upstream PR branches later).
  - *Turn it on:* always active.
  - *Files:* `echod/internal/android/logd/logd.go`, `logd_test.go`;
    `echod/internal/feature/presence/passover.go`, `presence.go`, `passover_test.go`;
    `echod/internal/feature/ytcast/play.go`, `lounge.go`, `lounge_dedup_test.go`;
    `echod/internal/feature/display/gpu_prof_fork.go`, `gpu_prof_open_unix_fork.go`,
    `gpu_prof_open_other_fork.go`, `gpu_prof_fork_test.go`; `echod/internal/lib/hass/signin.go`,
    `hass.go`, `signin_test.go`; `echod/internal/feature/sendspin/secure/store.go`,
    `encrypted_test.go`; `echod/internal/config/store.go`, `alive.go`, `alarms.go`,
    `config_test.go`; `echod/internal/hardware/metrics/flash.go`, `flash_test.go`;
    `echod/internal/feature/alarm/alarm.go`, `away.go`, `schedule.go`, `skip.go`, `away_test.go`.
    Reviewed across 4 rounds; tried on an Echo Show 8 1st gen.

- **Online radio player enhancements: playlists, inline ICY metadata, and AAC/HLS fallback** (on
  `develop`). Broadens direct online radio playback on the device's own audio player while keeping
  idle overhead at zero and normal MP3/Ogg/FLAC/WAV playback pure Go.
  - *How:*
    - Pure-Go playlist unwrapping resolves `.m3u`, `.pls` (ordered by `FileN`), and `.xspf`
      (`<location>`) links up to 3 hops and 4 fallback mirrors (64 KiB body cap, 4 s per-entry
      handshake cap on non-final entries) and detects `#EXT-X-` HLS manifests (including >64 KiB
      DVR playlists).
    - Inline SHOUTcast/Icecast metadata (`Icy-MetaData: 1` / `Icy-MetaInt`) is stripped in-line
      with zero extra goroutines and a single reusable `<= 4 KiB` buffer, using byte-safe ASCII
      matching, Windows-1252 fallback decoding, 1/sec coalescing rate limiting, and 15 s
      external-service poll pacing with outage takeover in Now Playing (`feature/home/meta.go`).
    - When built-in pure-Go decoders return `unplayable`, screen devices carrying `techo5-ffmpeg`
      (excluded on `dot` and `panel`) fall back to a single-threaded, audio-only `techo5-ffmpeg`
      helper (`-threads 1 -vn -sn -dn`, `nice -n 5`, `oom_score_adj = 1000`, `ulimit -v 196608`):
      zero-network `pipe:3` for AAC/HE-AAC/mislabelled ADTS reusing the already-open HTTP stream,
      and authenticated `publicGuardProxy` (refusing RFC1918, loopback, own IPs, link-local,
      multicast, and on-link LAN prefixes including global IPv6 `/64` subnets) + self-flushing
      `TECHO5-VIDEO-PROXY` fence sub-chain for internet HLS `.m3u8` even when `Video.On` is off.
    - SSRF and redirect hardening (`streamclient.go`, `netguard`) defeats mixed public+private DNS
      records, DNS rebinding, and pooled connection reuse (`publicStreamClient` + `httptrace.GotConn`
      `peerGuard`), while preserving dual-stack home servers, slow LAN DNS, guarded add-on
      public-to-LAN redirects, 30 s live connect/mirror budgets, and 8 s live silent-body recovery.
    - Standalone Radio Browser discovery and voice playback (`home/local.go`, `assistant/radio.go`)
      accept MP3, Ogg Vorbis, Ogg Opus, and FLAC natively without Music Assistant (plus
      AAC/HE-AAC/HLS when the external decoder is ready), falling back to Music Assistant on
      `unplayable`.
  - *Why fork-only:* wires `feature/media` to `feature/video`'s `techo5-ffmpeg` helper on screen
    devices (pure-Go playlist unwrapping, ICY metadata, and Ogg/Opus/FLAC Radio Browser support can
    be split out for upstream separately).
  - *Turn it on:* always active; AAC/HE-AAC/HLS fallback activates automatically on images carrying
    `techo5-ffmpeg` and falls through to Music Assistant / `OnUnplayable` on `dot` and `panel`.
  - *Files:* `echod/internal/feature/media/playlist_fork.go`, `icy_fork.go`, `fallback_fork.go`,
    `radio_enhancements_fork_test.go`, `stream.go`, `streamclient.go`, `mp3stream.go`, `player.go`,
    `resume.go`; `echod/internal/feature/video/audio_fork.go`, `audio_fork_test.go`, `guard.go`,
    `fence.go`; `echod/internal/feature/home/home.go`, `local.go`, `meta.go`,
    `icy_meta_fork_test.go`; `echod/internal/feature/assistant/radio.go`, `ma_test.go`;
    `echod/internal/lib/netguard/netguard.go`, `own_panel.go`;
    `echod/internal/hardware/metrics/addresses_panel.go`.
    Reviewed across 10 rounds; deployed and verified on an Echo Show 8 1st gen.

- **Local on-device dashboards, browser preview editor, GPU glass compositor & dashboard sync**
  (on `develop`, core split cleanly for future upstream PR extraction). Adds rich local JSON
  dashboards (`schema: 1`, raw-map preservation, canonical 12-char SHA-1 revision hashing) rendered
  natively on the device with a 12-column card grid, 1–4 weighted section columns, header/footer
  bands, pinned floating/flat edge docks, built-in `default` and `glass` (light/dark) skins, 19
  dedicated card types, templates, shareable export/import, offline state caching, an interactive
  on-device touch editor, a browser visual editor backed by an offscreen `PreviewHost` on `:8181`
  (`/dashboards/`, behind press-to-open `/setup` authorization), optional house-word-signed
  leader/follower dashboard sync (`/boards-sync/`, off by default), and a 60 fps GPU Glass/Default
  surface compositor (`fxProgBoardSurface` slot 31, zero ABI changes) covering live views,
  Kawase-blurred More-Info popups, on-device Edit Mode, per-tile entity hashing, minute-boundary
  idle sleep, GPU climate sheet backdrops over local boards, GPU slider drags on HA dashboards,
  and GPU drifting fog bands (`fxWeatherItemsShader` kind 3).
  - *Core (upstream-PR ready, CPU-complete, zero fork coupling):* `echod/internal/lib/dashdoc/`
    (including `direct.go` for direct LAN HTTP lights/switches),
    `echod/internal/lib/hass/live_watch.go`, `echod/internal/lib/locale/text_boards.go`,
    `echod/internal/feature/boards/` (including `direct.go` for WLED/Shelly/Tasmota/HTTP),
    `echod/internal/feature/dashboard/local.go`, `echod/internal/feature/display/board_*.go`
    (including `board_popup.go` capability-driven More-Info popups, `board_feedback.go`, and fast
    fixed-point integer CPU glass/blur paths in `board_theme.go`),
    `echod/internal/feature/remote/boards*.go`,
    plus minimal surgical hooks in `config/dashboard.go`, `component/all/all.go`,
    `dashboard/dashboard.go`, `dashboard/drawn.go`, `display/display.go`, `display/display_spot.go`,
    `display/drawn_cards.go`, `display/drawn.go`, `display/portrait_panel.go`,
    `display/sheet.go`, `display/pin.go`, `display/tessera.go`, `display/color_sheet.go`,
    `setup/setup.go`, `setup/dashboard_show.go`, and `remote/remote.go`.
  - *GPU acceleration layer (fork-isolated, all 32 shader slots 0..31 reused with zero ABI
    changes):* `echod/internal/feature/display/gpu_board_fork.go`, `gpu_board_fork_test.go`,
    `gpu_glyph_fork.go`, `gpu_glyph_fork_test.go` (shared GPU glyph/text atlas for zero-repaint
    live `%` and `MM:SS` readouts), `gpu_sheets_fork.go` (60 fps GPU Alarm Keypad, Vacuum, Media,
    and Quick Apps sheets over Kawase-blurred `t8` backdrop), `gpu_pages_fork.go`,
    `gpu_pages_fork_test.go` (GPU Calendar, Alerts, Deck non-overlapping 60 fps push-reveal page
    switches, Now Playing steady playback with 0 `t0` repaints across 1 s ticks + live `MM:SS`
    glyph atlas & SDF progress fill/knob — yielding to CPU when long titles scroll via `#1313` —
    and GPU `fxCloudy` weather forecast with 0-upload drifting cloud sprite + exact premultiplied
    foreground), plus hooks in `gpu_volume_fork.go`
    (60 fps zero-repaint GPU Volume drag slider over live GPU & clean CPU pages),
    `gpu_dash_fork.go` (plus `gpu_spot_fork.go` & `drawn_elements.go` yielding cleanly to CPU on
    explicit `techo5_fade` single/gallery picture cards), `gpu_controls_fork.go`,
    `gpu_blur_fork.go` (4-pass `t0→t7→t9→t7→t9`
    Kawase Glass frost and slot-revision-verified `t3`/`t8` freeze/blur), `gpu_overlay_fork.go`,
    `gpu_media_fork.go` (100% weather FX + unified layer `slide_static` photo clock/screensaver
    with zero-upload clock-target SDF press, single-pass `copyWashBrightest` wash, `shapesFresh`
    Weather Art `t1` reuse with `FXTexRevs` guards, and `slideStaticDrawerKey` Drawer stability,
    yielding cleanly to CPU when upstream's music-strip marquee `#1313` or slideshow caption
    fade-in is active),
    `gpu_picker_fork.go` (100% GPU
    Settings & Drawer pickers for both `<= 18` multi-column and `> 18` scrollable lists over
    dimmed `t3` freeze keeping Settings `t0`/`t1` and Drawer `t4`/`t5`/`t8` hot), `gpu_camera_fork.go`
    (partial bottom-strip 1 s countdown overlay updates), `gpu_clock_fork.go`, `gpu_face_fork.go`,
    `gpu_slots_fork.go`, `gpu_turn_fork.go`,
    `gpu_runtime_fork.go` (visible-tiles-only cold scroll-ring init via `PaintFXSurfacePartialInit`,
    `pressQuads` and `snapshotDropSet0Tail` separation keeping pulse-free Local Board receipts), `gpu_arch_fork.go` (`gpuPageID`, monotonic `FXTexRevs` dependency
    receipts, `fxProgSpecs` + unified `resolveLayerSetParams`, `clockPageHits` capture/publish,
    `gpuLookKey`, `paintInto`, unified `gpuLivePageForScene`), `gpu_invariants_fork_test.go`
    (`TestRendererHitFieldsClassified` reflection tripwire + `TestGPUWarmEqualsColdInvariants`
    Mesa llvmpipe harness), `gpu_ui_fork.go`, `hardware/gpu/{fx_fork.go,surface_fork.go}`
    (`FXTexRevs`, `PaintFXSurfacePartialInit`, `OP_POST_FILTER` E-ink affine ramp),
    `hardware/screen/{fx_fork.go,fx_other_fork.go}` (`CrownMainline` JD936x wake-from-off
    backlight pulse), fork-only `.github/workflows/gpu-fork.yml` (runs Mesa llvmpipe GPU suites on
    `develop` with `TECHO5_REQUIRE_GPU_TESTS=1`), plus minimal hooks in `render.go` (`skipHeader`),
    `render_camera.go` (`cameraFootStrip*`), `sheet_widgets.go` (`skipHeader`), and
    `under_drawer.go` (Now Playing track identity in `underKey`). Optional
    `tools/gpu/techo5-gpu.c` MT8163 on-demand burst clock boost (`TECHO5_GPU_CLOCK=max|off`,
    default auto-boost during animation/scroll bursts and relax after 600 ms idle), 1-deep async
    `fb_pan_worker` pthread overlapping `PresentAhead` pans (`fx_draw_later`/`redraw_later`) on
    3+ page fbdev rings, 128-bit aligned ARM NEON streaming copy (`copy_rgba_neon` +
    `copy_rgba_to_bgra`), and `OP_POST_FILTER` affine color post-filter for GPU E-ink rendering.

## Planned

- Nothing at the moment. (A louder, livelier speaker on the Echo Show 5 1st gen is now Stock volume
  curve, above: the Show's AFE.cfg bypasses AVL, so that stage was never the difference.)

## Merged upstream

- **Crown 6.18 DSI continuous-clock burst porches** (`fix/crown-618-dsi-burst-porches`, upstream
  #1344, in v1.6.91). Adds crown-scoped kernel patch `0139` in `tools/linux/mt8163/kernel/patches/`
  so MT8163 burst-mode panels running with continuous HS clock keep full 4-byte-aligned porch word
  counts. Upstream refined the patch comments and added `0141` for Crown restart stability. The
  branch can be deleted.

- **Resources reconnects** (`fix/resources-refresh`, upstream #1004, in v1.6.77). The Status card
  keeps its readings through a connection loss and tries again up to 30 seconds apart. The branch
  can be deleted.

- **Stop only the video asked for** (`fix/video-stop-id`, upstream #1003, in v1.6.77). On the Show
  and Spot, a controller's stop checks the id and takes that video out of the player under one lock.
  Upstream later extended `Stop` and `StopID` for `video.stream`. The branch can be deleted.

- **Resources on the setup page** (`feat/setup-resources`, upstream #950, in v1.6.74). The Status tab
  shows processor use, temperatures, memory, storage, flash wear and the busiest processes. Upstream
  removed unused `cmdline` test fixtures after merging it. The branch can be deleted.

- **Kept skin cards** (`perf/dashboard-card-keep`, upstream #937, in v1.6.69). A skin pack's cards,
  the page under the drawer and the glyphs drawn are kept and put back while nothing under them
  changed. Upstream added one review fix: the glyph cache hands out its own copy of a new mask. The
  branch can be deleted.

- **Dashboard slide holds its level** (`fix/dashboard-slide-holds-level`, upstream #936, in v1.6.69).
  The branch can be deleted.

- **WAV header bounds** (`fix/media-wav-header-bounds`, upstream #932, in v1.6.69). The branch can be
  deleted.

- **Echo reference on the Echo Show 5 1st gen** (`fix/checkers-echo-reference`, upstream #717, in
  v1.6.53). The 1st gen Show 5 cancels echo against `lib/echoref`'s software reference, read after read
  carrying on and held in place. Upstream changed one thing: a placement more than 2 ms away (`settle`,
  ours was 20 ms `keep`) for 25 reads in a row is followed, in case the capture's clock drifts from the
  speaker's; and a read with no delay rejoins. To check on the device that the reference still holds
  still over music (a raw capture and the fixed-response test). The branch can be deleted.

- **Romanian as a screen language** (`locale-romanian`, upstream #684, in v1.6.49). The branch can be
  deleted.

## Retired

- **Raw capture** (`fork/raw-capture`, not merged). Upstream's own raw dump (#749, in the
  v1.6.58 pre-release) does the same while the daemon runs: `echo <seconds> > /run/techo5/rawdump`
  writes the microphones, then the reference, as raw S24_3LE at 16 kHz (three bytes a sample) to
  `rawdump-<unix seconds>.s24` in a root-only folder (on flash where it fits, otherwise under /run), and
  removes the trigger when done. The fork's branch is no longer merged into `develop` and can be deleted.

- **Voice Quality** (`feat/voice-quality`, not proposed). Replies and announcements at 16, 24 or
  48 kHz. Upstream did the same for everyone in v1.6.64 (#858): announcements are asked for at the
  card's 48 kHz and every reply is fetched from its url at that rate, through the band-limited
  converter, with the speaker no longer offered to Home Assistant. That is this branch's Highest, which
  the devices here ran, so the branch is no longer merged into `develop` and can be deleted.
