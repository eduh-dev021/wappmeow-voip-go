/**
 * Video plane of the Go engine: probing, H.264 encoding at maximum
 * practical quality, frame extraction and live raw-frame encode sessions.
 *
 * @module
 */

import { checkStatus, loadWago, parseInfo, strBuf } from './core.ts'
import type { ExtractFramesOptions, VideoEncodeOptions, VideoInfo, VideoLiveOptions } from './types.ts'

/** Probes any media file (ffprobe under the hood). */
export function videoInfo(path: string): VideoInfo {
    const lib = loadWago()
    const buf = strBuf()
    const n = lib.wago_video_info(path, buf, buf.length)
    checkStatus(n, `wago_video_info(${path})`)
    return parseInfo<VideoInfo>(buf, n)
}

/** Re-encodes a video at maximum practical quality (libx264 CRF 14 default). */
export function encodeVideo(inPath: string, outPath: string, options: VideoEncodeOptions = {}): void {
    checkStatus(
        loadWago().wago_video_encode(inPath, outPath, JSON.stringify(options)),
        `wago_video_encode(${inPath} -> ${outPath})`
    )
}

/** Extracts frames as high-quality images into outDir; returns the count. */
export function extractFrames(inPath: string, outDir: string, options: ExtractFramesOptions = {}): number {
    const lib = loadWago()
    const count = new Int32Array(1)
    checkStatus(
        lib.wago_video_extract(inPath, outDir, JSON.stringify(options), Buffer.from(count.buffer)),
        `wago_video_extract(${inPath} -> ${outDir})`
    )
    return count[0]!
}

/**
 * Persistent raw-frame -> H.264 (Annex B) encoder session. Push raw frames
 * (default bgr24) in arbitrary chunk sizes, pull encoded H.264 chunks.
 * A Go goroutine keeps the ffmpeg pipes draining, so pushes never block
 * the JS thread.
 */
export class VideoLiveEncoder {
    readonly width: number
    readonly height: number
    readonly pixelFormat: string
    /** Expected raw frame size in bytes (w*h*3 for bgr24). */
    readonly frameBytes: number
    private readonly handle: number
    private closed = false

    private constructor(handle: number, info: { width: number; height: number; pixelFormat: string; frameBytes: number }) {
        this.handle = handle
        this.width = info.width
        this.height = info.height
        this.pixelFormat = info.pixelFormat
        this.frameBytes = info.frameBytes
    }

    /** Opens a live encode session (crf 18 / veryfast / zerolatency-friendly defaults). */
    static open(options: VideoLiveOptions): VideoLiveEncoder {
        const lib = loadWago()
        const buf = strBuf()
        const h = checkStatus(lib.wago_vlive_open(JSON.stringify(options), buf, buf.length), 'wago_vlive_open')
        const info = parseInfo<{ width: number; height: number; pixelFormat: string; frameBytes: number }>(
            buf,
            strLen(buf)
        )
        return new VideoLiveEncoder(h, info)
    }

    /** Pushes raw frame bytes (nil not needed: use `end()` to signal EOF). */
    push(data: Uint8Array | Buffer): void {
        this.assertNotClosed()
        const lib = loadWago()
        const buf = Buffer.isBuffer(data) ? data : Buffer.from(data.buffer, data.byteOffset, data.byteLength)
        checkStatus(lib.wago_vlive_push(this.handle, buf, buf.length), 'wago_vlive_push')
    }

    /** Signals end of input (encoder flushes and exits). */
    end(): void {
        this.assertNotClosed()
        checkStatus(loadWago().wago_vlive_push(this.handle, Buffer.alloc(0), 0), 'wago_vlive_push')
    }

    /**
     * Pulls an available H.264 Annex B chunk; null when nothing is ready;
     * false end-of-stream is signaled by `hasEnded()`.
     */
    read(maxBytes = 4 * 1024 * 1024): Buffer | null {
        this.assertNotClosed()
        const lib = loadWago()
        const out = Buffer.allocUnsafe(maxBytes)
        const n = lib.wago_vlive_read(this.handle, out, maxBytes)
        if (n === 0) return null
        if (n === -2) return null // stream ended
        if (n < 0) {
            // negative magnitude = needed size; retry once with the right buffer
            const need = -n
            const big = Buffer.allocUnsafe(need)
            const n2 = lib.wago_vlive_read(this.handle, big, need)
            checkStatus(n2, 'wago_vlive_read')
            return big.subarray(0, n2)
        }
        return out.subarray(0, n)
    }

    /** Whether the encoder exited; keep reading until read() drains. */
    isEnded(): boolean {
        this.assertNotClosed()
        return loadWago().wago_vlive_done(this.handle) === 1
    }

    /** Closes (kills) the encoder session. */
    close(): void {
        if (this.closed) return
        this.closed = true
        loadWago().wago_vlive_close(this.handle)
    }

    private assertNotClosed(): void {
        if (this.closed) throw new Error('VideoLiveEncoder already closed')
    }
}

function strLen(buf: Buffer): number {
    const i = buf.indexOf(0)
    return i === -1 ? buf.length : i
}
