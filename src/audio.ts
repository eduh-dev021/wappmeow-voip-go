/**
 * Audio plane of the Go engine: HD decode sessions, the call wire path,
 * max-quality encoding and one-shot DSP.
 *
 * @module
 */

import {
    WAGO_EOF,
    checkStatus,
    floatBuf,
    loadWago,
    parseInfo,
    readFloats,
    strBuf
} from './core.ts'
import type { AudioDecodeOptions, AudioEncodeOptions, AudioInfo, DspOptions, MeterResult, QualityLevel } from './types.ts'

/**
 * Streaming HD decoder of one input (any container/codec the host ffmpeg
 * supports, URLs included). Decodes to float PCM at `decode_rate`
 * (48 kHz stereo by default) — no 16-bit intermediate.
 */
export class AudioDecoder {
    readonly info: AudioInfo
    private readonly handle: number

    private constructor(handle: number, info: AudioInfo) {
        this.handle = handle
        this.info = info
    }

    /** Opens a decode session. */
    static open(path: string, options: AudioDecodeOptions = {}): AudioDecoder {
        const lib = loadWago()
        const buf = strBuf()
        const h = checkStatus(
            lib.wago_audio_open(path, JSON.stringify(options), buf, buf.length),
            `wago_audio_open(${path})`
        )
        return new AudioDecoder(h, parseInfo<AudioInfo>(buf, bufLength(buf)))
    }

    /**
     * Reads up to `maxSamples` interleaved float samples.
     * Returns fewer when less is decoded yet; null on end of stream.
     */
    read(maxSamples: number): Float32Array | null {
        const lib = loadWago()
        const buf = floatBuf(maxSamples)
        const n = lib.wago_audio_read_f32(this.handle, buf, maxSamples)
        if (n === WAGO_EOF) return null
        checkStatus(n, 'wago_audio_read_f32')
        return readFloats(buf, n)
    }

    /** Async iteration over chunks of `samples` interleaved floats. */
    async *chunks(samples = 16384): AsyncGenerator<Float32Array> {
        for (;;) {
            const chunk = this.read(samples)
            if (chunk === null) return
            if (chunk.length > 0) yield chunk
        }
    }

    /** Decodes the whole input into one interleaved Float32Array. */
    async readAll(): Promise<Float32Array> {
        const parts: Float32Array[] = []
        let total = 0
        for await (const chunk of this.chunks()) {
            parts.push(chunk)
            total += chunk.length
        }
        const out = new Float32Array(total)
        let off = 0
        for (const p of parts) {
            out.set(p, off)
            off += p.length
        }
        return out
    }

    /** Stops the decoder process and releases the handle. */
    close(): void {
        loadWago().wago_audio_close(this.handle)
    }
}

/**
 * The call wire path: HD decode at 48 kHz stereo followed by a pure-Go
 * downmix + windowed-sinc resample (+ optional AGC) to engine-rate mono
 * float — the highest-quality route into `client.voip.feedLiveAudio`.
 */
export class WireDecoder {
    readonly info: AudioInfo
    readonly engineRate: number
    private readonly handle: number

    private constructor(handle: number, info: AudioInfo, engineRate: number) {
        this.handle = handle
        this.info = info
        this.engineRate = engineRate
    }

    /** Opens a wire session (engine_rate defaults to 16000). */
    static open(path: string, options: AudioDecodeOptions = {}): WireDecoder {
        const lib = loadWago()
        const buf = strBuf()
        const h = checkStatus(
            lib.wago_wire_open(path, JSON.stringify(options), buf, buf.length),
            `wago_wire_open(${path})`
        )
        const info = parseInfo<AudioInfo>(buf, bufLength(buf))
        return new WireDecoder(h, info, info.engineRate ?? 16000)
    }

    /**
     * Reads up to `maxSamples` engine-rate mono floats.
     * null on end of stream.
     */
    read(maxSamples: number): Float32Array | null {
        const lib = loadWago()
        const buf = floatBuf(maxSamples)
        const n = lib.wago_wire_read_mono(this.handle, buf, maxSamples)
        if (n === WAGO_EOF) return null
        checkStatus(n, 'wago_wire_read_mono')
        return readFloats(buf, n)
    }

    /** Decodes everything into one mono engine-rate Float32Array. */
    async readAll(): Promise<Float32Array> {
        const parts: Float32Array[] = []
        let total = 0
        for (;;) {
            const chunk = this.read(65536)
            if (chunk === null) break
            if (chunk.length > 0) {
                parts.push(chunk)
                total += chunk.length
            }
        }
        const out = new Float32Array(total)
        let off = 0
        for (const p of parts) {
            out.set(p, off)
            off += p.length
        }
        return out
    }

    /** Releases the session. */
    close(): void {
        loadWago().wago_wire_close(this.handle)
    }
}

/** Re-encodes any input into a max-quality audio file (opus 256k VBR default). */
export function encodeAudio(inPath: string, outPath: string, options: AudioEncodeOptions = {}): void {
    checkStatus(
        loadWago().wago_audio_encode(inPath, outPath, JSON.stringify(options)),
        `wago_audio_encode(${inPath} -> ${outPath})`
    )
}

/**
 * Resamples a mono Float32 buffer with the windowed-sinc engine
 * (quality: 0 fast | 1 hq | 2 max).
 */
export function resampleBuffer(
    input: Float32Array,
    inRate: number,
    outRate: number,
    quality: QualityLevel = 1
): Float32Array {
    if (inRate === outRate) return input.slice()
    const maxOut = Math.ceil((input.length * outRate) / inRate) + 4096
    const lib = loadWago()
    const out = floatBuf(maxOut)
    const n = lib.wago_resample_f32(input, input.length, inRate, outRate, quality, out, maxOut)
    checkStatus(n, 'wago_resample_f32')
    return readFloats(out, n)
}

/** Applies a one-shot DSP chain (gain, normalize, AGC, soft clip) in place. */
export function applyDsp(
    buf: Float32Array,
    channels: number,
    sampleRate: number,
    options: DspOptions = {}
): Float32Array {
    // The C side mutates the buffer through the same memory when the typed
    // array is backed by external storage; to be portable we copy in/out.
    const lib = loadWago()
    const cbuf = floatBuf(buf.length)
    for (let i = 0; i < buf.length; i++) cbuf.writeFloatLE(buf[i]!, 4 * i)
    checkStatus(lib.wago_dsp_apply(cbuf, buf.length, channels, sampleRate, JSON.stringify(options)), 'wago_dsp_apply')
    for (let i = 0; i < buf.length; i++) buf[i] = cbuf.readFloatLE(4 * i)
    return buf
}

/** Measures RMS/peak (dBFS) and silence of an interleaved buffer. */
export function meter(buf: Float32Array, channels = 1): MeterResult {
    const lib = loadWago()
    const src = floatBuf(buf.length)
    for (let i = 0; i < buf.length; i++) src.writeFloatLE(buf[i]!, 4 * i)
    const out = strBuf()
    const n = lib.wago_meter_f32(src, buf.length, channels, out, out.length)
    checkStatus(n, 'wago_meter_f32')
    return JSON.parse(out.toString('utf8', 0, n)) as MeterResult
}

/** Length of the NUL-terminated string currently stored in buf. */
function bufLength(buf: Buffer): number {
    const i = buf.indexOf(0)
    return i === -1 ? buf.length : i
}
