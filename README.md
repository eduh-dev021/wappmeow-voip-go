# @eduh_dev021/wappmeow-voip-go

**Go-powered audio/video engine for [`@eduh_dev021/wappmeow-voip`](https://github.com/eduh-dev021/wappmeow-voip)** — a c-shared Go library (`libwago`) loaded through [koffi](https://koffi.dev) runtime FFI (no node-gyp, no native build step on Linux x64).

What you get on the audio side of a WhatsApp call:

- **HD decode pipeline** — every input decodes at 48 kHz stereo **float** (no 16-bit intermediate, unlike the stock `ffmpeg -ac 1 -ar 16000 -f s16le` path).
- **Windowed-sinc polyphase resampler** written in pure Go: Kaiser β=8 window, up to 128 taps and 4096 sub-phases with linear phase interpolation. Measured: **≈71 dB SNR** on a 1 kHz sweep and **82–105 dB alias attenuation** (steady state) going 48 kHz → 16 kHz.
- **Streaming AGC + soft limiter** — per-sample one-pole envelope, asymmetric attack/release, -1 dBFS tanh knee ceiling. Program loudness never pumps and never clips.
- **Live jitter-buffered pipeline** — push chunks from *any* sample rate (mono or interleaved stereo), pull fixed 60 ms / 960-sample MLow frames for `client.voip.feedLiveAudio`. Underruns emit silence so the call clock never stalls.
- **Stereo call recorder** — WAV float32 @48 kHz, left = inbound peer, right = outbound self, each side upsampled from 16 kHz by the sinc engine.
- **Video plane** — H.264 encode at **maximum practical quality** (libx264 high profile, CRF 14 default, slow preset, lanczos scaling), frame extraction (JPEG q2/PNG), probing, and a **live raw-frame → H.264 Annex B encoder** for real-time pipelines.

Everything runs in Go goroutines: ffmpeg children are managed with backpressured pipes, and **no FFI call ever blocks the JS thread** (decodes are non-blocking pulls).

> Call wire format note: the WhatsApp MLow engine itself runs at 16 kHz mono — that ceiling is set by the protocol, not this package. What this package does is make every step around it studio grade: float 48 kHz source decode, exact downmix, anti-aliased resample, loudness control and frame-exact pacing, plus lossless-quality recording of both sides.

## Install

```bash
npm install @eduh_dev021/wappmeow-voip-go @eduh_dev021/wappmeow-voip
```

Requirements:

| Requirement | Needed for | Notes |
| :--- | :--- | :--- |
| `ffmpeg` + `ffprobe` on PATH | decode/encode/probe | any build with libx264 + libopus (the standard distro ones have both) |
| Go ≥ 1.23 + a C compiler | other platforms | only to build `libwago` yourself (`npm run build:go`); linux-x64 ships prebuilt |

Check availability at runtime:

```ts
import { ffmpegAvailable, wagoVersion } from '@eduh_dev021/wappmeow-voip-go'

console.log(wagoVersion())        // '1.0.0'
console.log(ffmpegAvailable())    // true
```

## Quick start — play an HD file into a call

```ts
import { WaClient } from '@eduh_dev021/wappmeow'
import { voipPlugin } from '@eduh_dev021/wappmeow-voip'
import { VoipGoBridge } from '@eduh_dev021/wappmeow-voip-go'

const client = new WaClient({ store, sessionId: 'voice-bot', plugins: [voipPlugin()] })
const go = new VoipGoBridge(client)

client.on('voip_call_incoming', async (call) => {
    await client.voip.acceptCall(call.callId)

    // 48 kHz stereo float decode -> downmix -> sinc resample -> 16 kHz mono,
    // fed to the call in exact 60 ms frames
    await go.playFileToCall(call.callId, './welcome-hd.flac')

    // full-duplex stereo recording of the whole conversation
    go.recordCall(call.callId, './recordings/call.wav', (event, cb) =>
        client.on(event, cb))
})

client.on('voip_call_ended', (ev) => go.stopAll(ev.callId))
```

## Playing files at maximum quality

```ts
import { AudioDecoder, WireDecoder, encodeAudio } from '@eduh_dev021/wappmeow-voip-go'

// 1. HD decode session: 48 kHz stereo interleaved float, streamed
const dec = AudioDecoder.open('./song.flac')            // .open(path, { decode_rate: 48000 })
for await (const chunk of dec.chunks(16384)) {
    // chunk: interleaved Float32Array (L, R, L, R, ...)
}
const stereo = await dec.readAll()                     // or everything at once
dec.close()

// 2. Wire path: any file -> engine-rate mono (the loadAudio upgrade)
const wire = WireDecoder.open('./voice-note.ogg', {
    decode_rate: 48000,
    engine_rate: 16000,        // MLow engine rate
    quality: 2,               // 0 fast | 1 hq | 2 max (128 taps)
    agc: { target_rms: 0.1, max_gain_db: 12 }           // optional loudness control
})
const mono16k = await wire.readAll()                   // Float32Array @16 kHz
wire.close()

// 3. Re-encode at the highest quality WhatsApp accepts (Opus 256k VBR 48 kHz stereo)
encodeAudio('./input.wav', './out.opus')               // format: 'opus' | 'flac' | 'wav' | 'm4a'
```

## Live audio sources (TTS, mic, streaming)

```ts
import { LiveAudioPipeline } from '@eduh_dev021/wappmeow-voip-go'

const p = LiveAudioPipeline.open({
    engine_rate: 16000,
    frame_ms: 60,             // MLow frame size (960 samples)
    push_rate: 48000,         // rate of the chunks you push
    push_channel: 1,          // 1 mono | 2 interleaved stereo
    fill_silence: true,       // underruns emit silence frames (clock never stalls)
    agc: { target_rms: 0.1 }
})

// push from any source (TTS chunk, mic frame, decoded stream...)
p.push(float32Chunk)

// pull exact 60 ms frames for the call
const frame = p.pull()       // Float32Array(960) or null when dry
console.log(p.stats())       // { bufferedMs, underruns, overruns, pushedSamples, ... }
p.close()
```

The `VoipGoBridge` wraps the whole pattern with its own timer:

```ts
go.startLiveSource(callId, { push_rate: 24000, agc: { target_rms: 0.12 } })
tts.on('chunk', (pcm: Float32Array) => go.pushLiveChunk(callId, pcm))
go.liveStats(callId)         // jitter-buffer stats
go.stopLiveSource(callId)
```

## One-shot DSP and metering

```ts
import { applyDsp, meter, resampleBuffer, QUALITY } from '@eduh_dev021/wappmeow-voip-go'

// gain, peak normalize, AGC, soft clip (in place)
applyDsp(buf, /* channels */ 1, 16000, {
    gain_db: -3,
    normalize: { peak_target: 0.95 },
    agc: { target_rms: 0.1, max_gain_db: 12, attack_ms: 10, release_ms: 250 },
    soft_clip: true
})

// RMS/true-peak in dBFS
const m = meter(buf, 1)       // { rms_db, peak_db, silent, samples, channels }

// resampler with the same engine the wire path uses
const mono16k = resampleBuffer(stereoMono48k, 48000, 16000, QUALITY.MAX)
```

## Recording calls in stereo

```ts
import { CallRecorder, REC_INBOUND, REC_OUTBOUND } from '@eduh_dev021/wappmeow-voip-go'

const rec = CallRecorder.open('./call.wav', 48000, 2)
rec.push(REC_INBOUND, peerPcm16k)     // left channel, auto-upsampled 16k -> 48k
rec.push(REC_OUTBOUND, myPcm16k)      // right channel
rec.close()                            // finalizes the RIFF header
```

`VoipGoBridge.recordCall()` wires this to the call events automatically (inbound from `voip_call_inbound_audio`, outbound from the frames the bridge itself feeds).

## Video at maximum quality

```ts
import { encodeVideo, extractFrames, videoInfo, VideoLiveEncoder } from '@eduh_dev021/wappmeow-voip-go'

// 1. Re-encode at visual-lossless defaults: libx264 high profile, CRF 14, slow preset,
//    lanczos scaling, +faststart, audio copy
await encodeVideo('./in.mov', './out.mp4', {
    crf: 14,                  // 0 = true lossless
    preset: 'slow',
    profile: 'high',
    width: 1920               // height derived, aspect kept
})

// 2. Probe (ffprobe): width/height/fps/codec/bitrate/hasAudio...
const info = videoInfo('./out.mp4')

// 3. Extract frames at maximum JPEG quality
const n = extractFrames('./in.mov', './frames', { format: 'jpg', quality: 2 })

// 4. Live raw-frame -> H.264 encoder (bgr24 | rgb24 | yuv420p | gray in, Annex B out)
const enc = VideoLiveEncoder.open({ width: 640, height: 480, fps: 30, crf: 18, preset: 'veryfast' })
enc.push(rawBgr24Frame)      // frame size must be exactly w*h*3 (or w*h*3/2 for yuv420p)
enc.end()                    // signals EOF; encoder flushes
while (!enc.isEnded()) {
    const h264Chunk = enc.read()  // Buffer | null
}
enc.close()
```

> WhatsApp video calls negotiate H.264 over the relay. `@eduh_dev021/wappmeow-voip` currently offers video in the signaling but does not encode a video track; this package ships the production-grade encoder/decoder plane for it (CRF 14 / high profile / zero-latency live mode), ready to hook into the relay transport as the signaling support lands.

## The resampler, measured

All numbers from `go test ./internal/dsp/ -v` on this repository:

| Metric | Value |
| :--- | :--- |
| SNR, 1 kHz sine, 48 kHz → 16 kHz (fast / hq / max) | 69–71 dB |
| Alias attenuation, 10 kHz tone (hq / max) | 82.3 dB / 88.8 dB |
| Alias attenuation, 12 kHz tone (hq / max) | 93.8 dB / 105.6 dB |
| Streaming vs one-shot identity | exact (diff 0) |
| Throughput, MAX quality 48k stereo source → 16k mono | ~2.8 ms per second of audio (350× real time) |

For comparison, the stock path decodes straight to 16 kHz mono **s16le** with ffmpeg's default swr settings and a 16-bit quantization step — this engine keeps everything float until the very last sample and filters with a 128-tap Kaiser window.

## How it works

```
┌────────────────────── Node.js ──────────────────────┐
│  dist/index.js (CJS) / dist/esm (ESM) — TS bindings │
│  AudioDecoder · WireDecoder · LiveAudioPipeline ·   │
│  VideoLiveEncoder · CallRecorder · VoipGoBridge      │
└───────────────────────┬─────────────────────────────┘
                        │ koffi (runtime FFI, no node-gyp)
┌───────────────────────▼─────────────────────────────┐
│  libwago.so — Go 1.23 c-shared (zero external deps) │
│  dsp: windowed-sinc resampler · AGC · meter         │
│  audio: ffmpeg pipe sessions @48k f32 · recorder    │
│  video: libx264 encode · live raw-frame encoder      │
│  goroutines: pipe pumps + jitter buffers            │
└───────────────────────┬─────────────────────────────┘
                        │ pipes
┌───────────────────────▼─────────────────────────────┐
│  ffmpeg / ffprobe (host build: libx264, libopus, …)  │
└─────────────────────────────────────────────────────┘
```

wago drives ffmpeg through pipes instead of linking libav: the Go library stays pure-stdlib (the only cgo is the c-shared shim itself), works with any ffmpeg build, and inherits every codec the host ships. Long-running sessions run on goroutines with backpressured pipes, so the JS thread only ever does non-blocking pulls.

## Building libwago for other platforms

The npm package ships `prebuilds/linux-x64/libwago.so`. For anything else (or after changing the Go source):

```bash
npm run build:go     # go build -buildmode=c-shared -> prebuilds/<plat>-<arch>/
```

Set `WAGO_LIB_PATH=/path/to/libwago.so` (or pass the path to `loadWago(path)`) to load a custom build.

## API surface

| Export | What it does |
| :--- | :--- |
| `AudioDecoder.open(path, opts?)` | HD 48 kHz stereo float decode session (`read`, `chunks`, `readAll`, `close`) |
| `WireDecoder.open(path, opts?)` | HD decode → downmix → sinc resample (+AGC) → engine-rate mono |
| `encodeAudio(in, out, opts?)` | Opus 256k VBR / FLAC / WAV float / M4A encoding |
| `resampleBuffer(buf, inRate, outRate, quality)` | one-shot mono sinc resample |
| `applyDsp(buf, channels, rate, opts)` | gain / normalize / AGC / soft-clip chain (in place) |
| `meter(buf, channels)` | RMS + true peak in dBFS, silence detection |
| `LiveAudioPipeline.open(opts?)` | jitter-buffered any-rate → engine-rate frame server |
| `CallRecorder.open(path, rate?, channels?)` | streaming stereo WAV recorder with per-channel upsampling |
| `videoInfo(path)` | ffprobe metadata |
| `encodeVideo(in, out, opts?)` | H.264 max-quality encode |
| `extractFrames(in, dir, opts?)` | high-quality frame extraction |
| `VideoLiveEncoder.open(opts)` | live raw-frame → H.264 Annex B session |
| `VoipGoBridge(client)` | `playFileToCall`, `startLiveSource`, `pushLiveChunk`, `recordCall`, `stopAll` |
| `loadWago(path?)`, `wagoVersion()`, `ffmpegAvailable()` | library lifecycle |

## Quality levels

| Level | Taps | Phases | Use |
| :--- | :--- | :--- | :--- |
| `QUALITY.FAST` (0) | 32 | 1024 | realtime re-processing of long streams on weak boxes |
| `QUALITY.HQ` (1) | 64 | 2048 | default everywhere |
| `QUALITY.MAX` (2) | 128 | 4096 | final-quality wire path and offline resampling |

## Tests

```bash
npm test                 # node:test suite: DSP SNR/alias, decoders, live pipeline,
                         # video encode/extract/live roundtrip, recorder, bridge pacing
cd . && go test ./...    # Go unit tests + benchmarks (resampler SNR, anti-alias, AGC)
```

## License

MIT — © Eduardo Develop (`@eduh_dev021`).
