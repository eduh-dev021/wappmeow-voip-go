/**
 * koffi FFI bridge to libwago (the Go engine). Loads the prebuilt shared
 * library for the current platform or the one pointed to by
 * WAGO_LIB_PATH / the explicit argument.
 *
 * All FFI declarations live here; the rest of the package uses the typed
 * wrappers built on top of them.
 *
 * @module
 */

import { existsSync } from 'node:fs'
import { join } from 'node:path'

import koffi from 'koffi'

/** C ABI conventions of libwago. */
export const WAGO_EOF = -2

/** Raw FFI function surface of libwago. */
export interface WagoLib {
    wago_version(dst: Buffer, cap: number): number
    wago_ffmpeg_ok(): number
    wago_last_error(dst: Buffer, cap: number): number
    wago_shutdown(): void

    wago_audio_open(path: string, opts: string, info: Buffer, cap: number): number
    wago_audio_read_f32(h: number, out: Buffer, max: number): number
    wago_audio_close(h: number): void

    wago_wire_open(path: string, opts: string, info: Buffer, cap: number): number
    wago_wire_read_mono(h: number, out: Buffer, max: number): number
    wago_wire_close(h: number): void

    wago_resample_f32(
        input: Float32Array | Buffer,
        inLen: number,
        inRate: number,
        outRate: number,
        quality: number,
        out: Buffer,
        maxOut: number
    ): number
    wago_dsp_apply(buf: Buffer, len: number, channels: number, rate: number, opts: string): number
    wago_meter_f32(input: Float32Array | Buffer, len: number, channels: number, dst: Buffer, cap: number): number

    wago_live_open(opts: string, info: Buffer, cap: number): number
    wago_live_push(h: number, data: Float32Array | Buffer, len: number): number
    wago_live_pull(h: number, out: Buffer, max: number): number
    wago_live_stats(h: number, dst: Buffer, cap: number): number
    wago_live_close(h: number): void

    wago_audio_encode(inputPath: string, outPath: string, opts: string): number

    wago_video_info(path: string, dst: Buffer, cap: number): number
    wago_video_encode(inputPath: string, outPath: string, opts: string): number
    wago_video_extract(inputPath: string, outDir: string, opts: string, outCount: Int32Array | Buffer): number

    wago_vlive_open(opts: string, info: Buffer, cap: number): number
    wago_vlive_push(h: number, data: Buffer | Uint8Array, len: number): number
    wago_vlive_read(h: number, out: Buffer, max: number): number
    wago_vlive_done(h: number): number
    wago_vlive_close(h: number): void

    wago_rec_open(path: string, rate: number, channels: number): number
    wago_rec_push(h: number, data: Float32Array | Buffer, len: number, ch: number, srcRate: number): number
    wago_rec_close(h: number): number
}

let cached: WagoLib | null = null

/** Buffer size used for every C string out-param. */
const STR_BUF = 64 * 1024

function moduleDir(): string {
    // CJS: plain __dirname. The ESM build gets an equivalent injected at
    // the top of each file by scripts/finalize-esm.cjs.
    return __dirname
}

function prebuiltName(): string {
    switch (process.platform) {
        case 'linux':
            return process.arch === 'arm64' ? 'linux-arm64/libwago.so' : 'linux-x64/libwago.so'
        case 'darwin':
            return process.arch === 'arm64' ? 'darwin-arm64/libwago.dylib' : 'darwin-x64/libwago.dylib'
        case 'win32':
            return process.arch === 'x64' ? 'win-x64/wago.dll' : 'win-arm64/wago.dll'
        default:
            throw new Error(`libwago has no prebuilt for ${process.platform}-${process.arch}`)
    }
}

/** Resolves the library path candidates. */
export function resolveLibPath(explicit?: string): string {
    if (explicit && existsSync(explicit)) return explicit
    const fromEnv = process.env['WAGO_LIB_PATH']
    if (fromEnv && existsSync(fromEnv)) return fromEnv
    // CJS build: dist/core.js -> dist/../prebuilds = package root.
    // ESM build: dist/esm/core.js -> needs dist/esm/../../prebuilds.
    // Both variants are listed; the missing ones simply fail existsSync.
    const candidates = [
        join(moduleDir(), '..', 'prebuilds', prebuiltName()),
        join(moduleDir(), '..', '..', 'prebuilds', prebuiltName()),
        join(process.cwd(), 'prebuilds', prebuiltName())
    ]
    for (const c of candidates) {
        if (existsSync(c)) return c
    }
    throw new Error(
        `libwago not found for ${process.platform}-${process.arch}. Tried: ${candidates.join(', ')}. ` +
            'Build it with `npm run build:go` (requires Go + gcc) or set WAGO_LIB_PATH.'
    )
}

/** Loads (and caches) the Go engine. */
export function loadWago(explicitPath?: string): WagoLib {
    if (cached) return cached
    const path = resolveLibPath(explicitPath)
    const lib = koffi.load(path)
    cached = {
        wago_version: lib.func('int wago_version(char *dst, int cap)'),
        wago_ffmpeg_ok: lib.func('int wago_ffmpeg_ok()'),
        wago_last_error: lib.func('int wago_last_error(char *dst, int cap)'),
        wago_shutdown: lib.func('void wago_shutdown()'),

        wago_audio_open: lib.func('int wago_audio_open(const char *path, const char *opts, char *info, int cap)'),
        wago_audio_read_f32: lib.func('int wago_audio_read_f32(int h, float *out, int max)'),
        wago_audio_close: lib.func('void wago_audio_close(int h)'),

        wago_wire_open: lib.func('int wago_wire_open(const char *path, const char *opts, char *info, int cap)'),
        wago_wire_read_mono: lib.func('int wago_wire_read_mono(int h, float *out, int max)'),
        wago_wire_close: lib.func('void wago_wire_close(int h)'),

        wago_resample_f32: lib.func(
            'int wago_resample_f32(const float *in, int in_len, int in_rate, int out_rate, int quality, float *out, int max_out)'
        ),
        wago_dsp_apply: lib.func('int wago_dsp_apply(float *buf, int len, int channels, int rate, const char *opts)'),
        wago_meter_f32: lib.func('int wago_meter_f32(const float *in, int len, int channels, char *dst, int cap)'),

        wago_live_open: lib.func('int wago_live_open(const char *opts, char *info, int cap)'),
        wago_live_push: lib.func('int wago_live_push(int h, const float *data, int len)'),
        wago_live_pull: lib.func('int wago_live_pull(int h, float *out, int max)'),
        wago_live_stats: lib.func('int wago_live_stats(int h, char *dst, int cap)'),
        wago_live_close: lib.func('void wago_live_close(int h)'),

        wago_audio_encode: lib.func('int wago_audio_encode(const char *in, const char *out, const char *opts)'),

        wago_video_info: lib.func('int wago_video_info(const char *path, char *dst, int cap)'),
        wago_video_encode: lib.func('int wago_video_encode(const char *in, const char *out, const char *opts)'),
        wago_video_extract: lib.func(
            'int wago_video_extract(const char *in, const char *out_dir, const char *opts, int *out_count)'
        ),

        wago_vlive_open: lib.func('int wago_vlive_open(const char *opts, char *info, int cap)'),
        wago_vlive_push: lib.func('int wago_vlive_push(int h, const void *data, int len)'),
        wago_vlive_read: lib.func('int wago_vlive_read(int h, void *out, int max)'),
        wago_vlive_done: lib.func('int wago_vlive_done(int h)'),
        wago_vlive_close: lib.func('void wago_vlive_close(int h)'),

        wago_rec_open: lib.func('int wago_rec_open(const char *path, int rate, int channels)'),
        wago_rec_push: lib.func('int wago_rec_push(int h, const float *data, int len, int ch, int src_rate)'),
        wago_rec_close: lib.func('int wago_rec_close(int h)')
    }
    return cached
}

/** Reads a NUL-terminated C string produced by a wago call. */
export function readCString(buf: Buffer, ret: number): string {
    if (ret < 0) throw new Error('wago string output did not fit the buffer')
    return buf.toString('utf8', 0, ret)
}

/** Allocates the standard string out-buffer. */
export function strBuf(): Buffer {
    return Buffer.alloc(STR_BUF)
}

/** Throws a WagoError with the lib message when status < 0 (unless -2/EOF). */
export function checkStatus(status: number, what: string): number {
    if (status >= 0) return status
    const lib = loadWago()
    let msg = 'unknown error'
    try {
        const buf = strBuf()
        const n = lib.wago_last_error(buf, buf.length)
        msg = readCString(buf, n)
    } catch {
        // keep the fallback message
    }
    throw new WagoError(`${what} failed: ${msg}`)
}

/** Error carrying the engine message from wago_last_error. */
export class WagoError extends Error {
    constructor(message: string) {
        super(message)
        this.name = 'WagoError'
    }
}

/** Engine version string. */
export function wagoVersion(): string {
    const lib = loadWago()
    const buf = strBuf()
    return readCString(buf, lib.wago_version(buf, buf.length))
}

/** Whether ffmpeg + ffprobe are usable on PATH. */
export function ffmpegAvailable(): boolean {
    return loadWago().wago_ffmpeg_ok() === 1
}

/** Allocates a float out-buffer for `n` samples. */
export function floatBuf(n: number): Buffer {
    return Buffer.allocUnsafe(4 * n)
}

/** Copies a C float buffer into a fresh Float32Array. */
export function readFloats(buf: Buffer, n: number): Float32Array {
    const out = new Float32Array(n)
    for (let i = 0; i < n; i++) out[i] = buf.readFloatLE(4 * i)
    return out
}

/** Parses the JSON info returned by open calls. */
export function parseInfo<T>(buf: Buffer, ret: number): T {
    return JSON.parse(readCString(buf, ret)) as T
}
