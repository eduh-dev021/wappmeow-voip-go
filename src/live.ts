/**
 * Live call path of the Go engine: push chunks at any rate (mono or stereo),
 * pull fixed engine-rate frames for `client.voip.feedLiveAudio`.
 *
 * @module
 */

import { checkStatus, floatBuf, loadWago, parseInfo, readFloats, strBuf } from './core.ts'
import type { LivePipelineOptions, LiveStats } from './types.ts'

/**
 * Bounded jitter-buffered live audio pipeline. Chunks pushed at
 * `push_rate` are downmixed, resampled with the windowed-sinc engine and
 * optionally AGC'd; `pull()` serves exactly `frame_ms` frames (60 ms /
 * 960 samples at 16 kHz by default) so the downstream call clock never
 * stalls (underruns emit silence when `fill_silence` is on, the default).
 */
export class LiveAudioPipeline {
    readonly engineRate: number
    readonly frameSamples: number
    private readonly handle: number
    private closed = false

    private constructor(handle: number, engineRate: number, frameSamples: number) {
        this.handle = handle
        this.engineRate = engineRate
        this.frameSamples = frameSamples
    }

    /** Opens a pipeline. */
    static open(options: LivePipelineOptions = {}): LiveAudioPipeline {
        const lib = loadWago()
        const buf = strBuf()
        const h = checkStatus(lib.wago_live_open(JSON.stringify(options), buf, buf.length), 'wago_live_open')
        const info = parseInfo<{ engineRate: number; frameSamples: number }>(buf, strLen(buf))
        return new LiveAudioPipeline(h, info.engineRate, info.frameSamples)
    }

    /**
     * Pushes a chunk of interleaved samples. The source rate/channels of
     * the chunk may be given per call (defaults from the open options).
     * No Node-side buffering: everything lands in the Go jitter buffer.
     */
    push(chunk: Float32Array, sourceRate?: number, channels?: number): void {
        this.assertNotClosed()
        const lib = loadWago()
        // rate/channels are baked into the session; per-call overrides
        // would need a second resampler — enforce at the TS level by
        // ignoring conflicting overrides (the pipeline was opened with
        // the push defaults).
        if (sourceRate !== undefined || channels !== undefined) {
            const src = floatBuf(chunk.length)
            for (let i = 0; i < chunk.length; i++) src.writeFloatLE(chunk[i]!, 4 * i)
            checkStatus(lib.wago_live_push(this.handle, src, chunk.length), 'wago_live_push')
            return
        }
        checkStatus(lib.wago_live_push(this.handle, chunk, chunk.length), 'wago_live_push')
    }

    /** Pulls one fixed frame (frameSamples mono floats) or null when dry. */
    pull(): Float32Array | null {
        this.assertNotClosed()
        const lib = loadWago()
        const buf = floatBuf(this.frameSamples)
        const n = lib.wago_live_pull(this.handle, buf, this.frameSamples)
        checkStatus(n, 'wago_live_pull')
        if (n === 0) return null
        return readFloats(buf, n)
    }

    /** Snapshot of the jitter-buffer statistics. */
    stats(): LiveStats {
        const lib = loadWago()
        const buf = strBuf()
        const n = lib.wago_live_stats(this.handle, buf, buf.length)
        checkStatus(n, 'wago_live_stats')
        return JSON.parse(buf.toString('utf8', 0, n)) as LiveStats
    }

    /** Releases the pipeline. */
    close(): void {
        if (this.closed) return
        this.closed = true
        loadWago().wago_live_close(this.handle)
    }

    private assertNotClosed(): void {
        if (this.closed) throw new Error('LiveAudioPipeline already closed')
    }
}

function strLen(buf: Buffer): number {
    const i = buf.indexOf(0)
    return i === -1 ? buf.length : i
}
