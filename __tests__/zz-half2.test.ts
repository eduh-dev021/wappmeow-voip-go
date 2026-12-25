import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdtempSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { describe, test } from 'node:test'

import { AudioDecoder, WireDecoder, applyDsp, meter, resampleBuffer } from '../src/index.ts'
import { QUALITY, VideoLiveEncoder, encodeVideo, extractFrames, videoInfo } from '../src/index.ts'
import { CallRecorder, REC_INBOUND, REC_OUTBOUND } from '../src/index.ts'
import { LiveAudioPipeline } from '../src/index.ts'
import { VoipGoBridge } from '../src/index.ts'
import { ffmpegAvailable, wagoVersion } from '../src/index.ts'

const TMP = mkdtempSync(join(tmpdir(), 'wago-test-'))

function ffmpeg(args: string[]): void {
    execFileSync('ffmpeg', ['-hide_banner', '-loglevel', 'error', '-y', ...args], { stdio: 'pipe' })
}

/** Generates a 48 kHz stereo WAV sine for decode tests. */
function makeSineWav(path: string, seconds = 2, freq = 1000): void {
    ffmpeg([
        '-f', 'lavfi', '-i', `sine=frequency=${freq}:duration=${seconds}:sample_rate=48000`,
        '-ac', '2', '-c:a', 'pcm_s16le', path
    ])
}

describe('wago engine', () => {
    test('WireDecoder produces engine-rate mono (~duration x 16k)', async () => {
        const wav = join(TMP, 'sine2.wav')
        makeSineWav(wav, 2)
        const wire = WireDecoder.open(wav)
        assert.equal(wire.engineRate, 16000)
        const mono = await wire.readAll()
        assert.ok(Math.abs(mono.length - 32000) < 400, `mono samples ${mono.length}`)
        wire.close()
    })

    test('LiveAudioPipeline paces 60 ms frames with AGC', () => {
        const p = LiveAudioPipeline.open({ push_rate: 48000, push_channel: 1, agc: { target_rms: 0.1 } })
        // push 1 s of a quiet 44.1k-ish mono signal at 48k
        const chunk = new Float32Array(48000)
        for (let i = 0; i < chunk.length; i++) chunk[i] = Math.sin((2 * Math.PI * 440 * i) / 48000) * 0.02
        p.push(chunk)
        let frames = 0
        let rmsSum = 0
        for (;;) {
            const f = p.pull()
            if (f === null) break
            frames++
            for (const v of f) rmsSum += v * v
        }
        // 1 s @16k = 16 frames of 60 ms (some may be silence-filled tail)
        assert.ok(frames >= 15 && frames <= 18, `frames ${frames}`)
        const rms = Math.sqrt(rmsSum / (frames * 960))
        // AGC target is 0.1 RMS but max gain (12 dB) caps it at ~0.08 for this input
        assert.ok(rms > 0.02, `output rms ${rms.toFixed(4)} lifted above the 0.02 input`)
        p.close()
    })

    test('videoInfo + encodeVideo (h264 high profile) + extractFrames', () => {
        const src = join(TMP, 'in.mp4')
        ffmpeg([
            '-f', 'lavfi', '-i', 'testsrc2=duration=1:size=320x240:rate=10',
            '-c:v', 'libx264', '-pix_fmt', 'yuv420p', src
        ])
        const info = videoInfo(src)
        assert.equal(info.width, 320)
        assert.equal(info.height, 240)
        assert.equal(info.hasVideo, true)

        const out = join(TMP, 'max.mp4')
        encodeVideo(src, out, { crf: 14, preset: 'veryfast' })
        const encoded = videoInfo(out)
        assert.equal(encoded.videoCodec, 'h264')
        assert.ok(encoded.durationSec > 0.9)
        assert.ok(encoded.bitrate > 0)

        const frames = extractFrames(src, join(TMP, 'frames'), { format: 'jpg', quality: 2 })
        assert.ok(frames >= 9, `frames ${frames}`)
    })

    test('VideoLiveEncoder turns raw bgr24 frames into H.264 annex-b', async () => {
        const enc = VideoLiveEncoder.open({ width: 64, height: 64, fps: 10, crf: 20, preset: 'ultrafast' })
        try {
            assert.equal(enc.frameBytes, 64 * 64 * 3)
            // 10 frames of a red/green gradient
            for (let f = 0; f < 10; f++) {
                const frame = Buffer.alloc(enc.frameBytes)
                for (let y = 0; y < 64; y++) {
                    for (let x = 0; x < 64; x++) {
                        const o = (y * 64 + x) * 3
                        frame[o] = (x * 4) % 256 // B
                        frame[o + 1] = (y * 4) % 256 // G
                        frame[o + 2] = ((x + y + f * 8) * 2) % 256 // R
                    }
                }
                enc.push(frame)
            }
            enc.end()
            // poll until the encoder exits and the output drains
            let total = 0
            let chunks = 0
            for (let poll = 0; poll < 2000; poll++) {
                const chunk = enc.read()
                if (chunk !== null) {
                    total += chunk.length
                    chunks++
                } else if (enc.isEnded()) {
                    // drain anything still buffered, then stop
                    for (;;) {
                        const rest = enc.read()
                        if (rest === null) break
                        total += rest.length
                        chunks++
                    }
                    break
                }
                await new Promise((r) => setTimeout(r, 5))
            }
            assert.ok(total > 500, `encoded ${total} bytes in ${chunks} chunks`)
        } finally {
            enc.close()
        }
    })

    test('CallRecorder writes a stereo 48 kHz float WAV', () => {
        const out = join(TMP, 'call.wav')
        const rec = CallRecorder.open(out, 48000, 2)
        const inbound = new Float32Array(16000) // 1 s @16k
        for (let i = 0; i < inbound.length; i++) inbound[i] = Math.sin((2 * Math.PI * 300 * i) / 16000) * 0.3
        rec.push(REC_INBOUND, inbound)
        rec.push(REC_OUTBOUND, inbound)
        rec.close()
        const info = videoInfo(out) // ffprobe reads WAVs too
        assert.equal(info.hasAudio, true)
        assert.equal(info.audioChannels, 2)
        assert.ok(Math.abs(info.audioRate - 48000) < 1, `rate ${info.audioRate}`)
        assert.ok(info.durationSec > 0.9 && info.durationSec < 1.1, `duration ${info.durationSec}`)
    })

})
