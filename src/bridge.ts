/**
 * Integration bridge between the Go engine and `@eduh_dev021/wappmeow-voip`:
 * HD file playback into a call, live TTS/mic sources, and stereo call
 * recording — all through the public `client.voip` plugin surface
 * (`setExternalAudioMode` + `feedLiveAudio` + call events).
 *
 * @module
 */

import { WireDecoder } from './audio.ts'
import { LiveAudioPipeline } from './live.ts'
import { CallRecorder, REC_INBOUND, REC_OUTBOUND } from './recorder.ts'
import type { AgcOptions, LivePipelineOptions, QualityLevel } from './types.ts'

/** The `client.voip` surface the bridge needs (implemented by wappmeow-voip). */
export interface VoipClientLike {
    voip: {
        setExternalAudioMode(callId: string, enabled: boolean): void
        feedLiveAudio(callId: string, data: Float32Array): number
        /** Live-feed backlog in ms, when the plugin exposes it. */
        getLiveBufferMs?(callId: string): number
        /** Backpressure watermarks (pauseMs / resumeMs), when exposed. */
        getFeedWatermarksMs?(): { pauseMs: number; resumeMs: number }
    }
}

/** Subscription handle of the wappmeow event emitter. */
export interface EventSubscription {
    remove?: () => void
    off?: () => void
    close?: () => void
}

export function removeSubscription(sub: EventSubscription | undefined | void): void {
    if (!sub) return
    if (typeof sub.remove === 'function') sub.remove()
    else if (typeof sub.off === 'function') sub.off()
    else if (typeof sub.close === 'function') sub.close()
}

/** Options for `playFileToCall`. */
export interface PlayFileOptions {
    quality?: QualityLevel
    agc?: AgcOptions
    /** Frame push interval (default 60 ms). */
    frameMs?: number
    /** Called once when playback aborts on an error; the timer never throws. */
    onError?: (err: unknown) => void
}

/** Concatenates two Float32Arrays. */
function concatFloats(a: Float32Array, b: Float32Array): Float32Array {
    const out = new Float32Array(a.length + b.length)
    out.set(a, 0)
    out.set(b, a.length)
    return out
}

/** Options for `startLiveSource`. */
export interface LiveSourceOptions extends LivePipelineOptions {
    /** Push interval for feeding the call (default = frame_ms). */
    feedIntervalMs?: number
    /** Called once when the live source aborts on an error; the timer never throws. */
    onError?: (err: unknown) => void
}

interface ActivePlayback {
    timer: NodeJS.Timeout
    wire: WireDecoder
    paused: boolean
}

interface ActiveLive {
    timer: NodeJS.Timeout
    pipeline: LiveAudioPipeline
}

/**
 * One bridge per WaClient. Owns the playback timers, live pipelines and
 * recorders keyed by callId:
 *
 * ```ts
 * const go = new VoipGoBridge(client)
 * client.on('voip_call_incoming', async (call) => {
 *     await client.voip.acceptCall(call.callId)
 *     await go.playFileToCall(call.callId, './welcome-hd.flac')
 * })
 * ```
 */
export class VoipGoBridge {
    private readonly client: VoipClientLike
    private readonly playbacks = new Map<string, ActivePlayback>()
    private readonly lives = new Map<string, ActiveLive>()
    private readonly recorders = new Map<string, { rec: CallRecorder; subs: EventSubscription[] }>()

    constructor(client: VoipClientLike) {
        this.client = client
    }

    /**
     * Plays a pre-recorded file into an active call at studio quality:
     * decodes at 48 kHz stereo float (no 16-bit intermediate), downmixes
     * and resamples to the MLow engine rate with the windowed-sinc engine
     * and paces 60 ms frames into `feedLiveAudio`.
     */
    async playFileToCall(callId: string, path: string, options: PlayFileOptions = {}): Promise<void> {
        this.stopFile(callId)
        const wire = WireDecoder.open(path, {
            decode_rate: 48000,
            engine_rate: 16000,
            quality: options.quality ?? 1,
            agc: options.agc
        })
        const frameMs = options.frameMs ?? 60
        const engineRate = wire.engineRate
        const frameSamples = Math.round((engineRate * frameMs) / 1000)
        try {
            this.client.voip.setExternalAudioMode(callId, true)
        } catch (err) {
            // e.g. remote-media calls reject external audio: fail before any timer exists
            wire.close()
            throw err
        }

        const active: ActivePlayback = { timer: undefined as unknown as NodeJS.Timeout, wire, paused: false }
        // Backpressure: the call consumes frames in real time, so feeding
        // faster only overflows the plugin's live ring (which drops/skips
        // audio). Feeding pauses at `pauseMs` of backlog and resumes below it.
        const marks = this.client.voip.getFeedWatermarksMs?.() ?? { pauseMs: 120, resumeMs: 60 }
        const pauseMs = Math.max(marks.pauseMs, frameMs * 2)
        let fedMs = 0
        let firstFeedAt = 0
        let eof = false
        let drainDeadline = Number.POSITIVE_INFINITY
        const bufferedMs = (): number => {
            const remote = this.client.voip.getLiveBufferMs?.(callId)
            if (typeof remote === 'number' && remote >= 0) return remote
            // no remote gauge: assume real-time consumption since the first frame
            return firstFeedAt ? Math.max(0, fedMs - (Date.now() - firstFeedAt)) : 0
        }
        // Frame accumulator: partial decoder reads are joined until a
        // full frameSamples frame is ready, so the call clock is fed
        // exact frames and the downstream engine pacing stays clean.
        let pending: Float32Array | null = null
        const timer = setInterval(() => {
            try {
                if (active.paused) return
                if (eof) {
                    // Decoder is done: let the ring drain so the caller hears
                    // the tail before external mode goes off.
                    if (bufferedMs() <= 40 || Date.now() >= drainDeadline) this.stopFile(callId)
                    return
                }
                if (bufferedMs() >= pauseMs) return
                while (!eof && bufferedMs() < pauseMs) {
                    const chunk = wire.read(frameSamples)
                    if (chunk === null) {
                        // decoder EOF: flush any partial tail, then drain
                        eof = true
                        if (pending !== null && pending.length > 0) this.feed(callId, pending)
                        pending = null
                        drainDeadline = Date.now() + bufferedMs() + 1500
                        break
                    }
                    if (chunk.length > 0) pending = pending === null ? chunk : concatFloats(pending, chunk)
                    while (pending !== null && pending.length >= frameSamples) {
                        const frame = pending.subarray(0, frameSamples)
                        if (!firstFeedAt) firstFeedAt = Date.now()
                        this.feed(callId, frame)
                        fedMs += frameMs
                        pending = pending.length === frameSamples ? null : pending.slice(frameSamples)
                    }
                }
            } catch (err) {
                // A timer callback must never throw (it would take down the
                // host process); surface the failure and stop cleanly.
                this.stopFile(callId)
                this.reportError(err, options.onError)
            }
        }, frameMs)
        active.timer = timer
        this.playbacks.set(callId, active)
        // Warm the decoder so the first frames are ready before the first tick
        await new Promise((resolve) => setTimeout(resolve, Math.min(frameMs * 3, 150)))
    }

    /** Stops the file playback of a call (and disables external mode). */
    stopFile(callId: string): void {
        const active = this.playbacks.get(callId)
        if (!active) return
        clearInterval(active.timer)
        active.wire.close()
        this.playbacks.delete(callId)
        try {
            this.client.voip.setExternalAudioMode(callId, false)
        } catch {
            // call may already be over
        }
    }

    /** Pauses/resumes the file playback of a call. */
    pauseFile(callId: string, paused: boolean): void {
        const active = this.playbacks.get(callId)
        if (active) active.paused = paused
    }

    /**
     * Starts a live audio source for a call (TTS / mic / streaming). Push
     * chunks from any sample rate with `pushLiveChunk`; the Go pipeline
     * resamples, AGCs and paces the engine frames on its own timer.
     */
    startLiveSource(callId: string, options: LiveSourceOptions = {}): void {
        this.stopLiveSource(callId)
        const pipeline = LiveAudioPipeline.open({
            engine_rate: 16000,
            frame_ms: 60,
            fill_silence: true,
            ...options
        })
        this.client.voip.setExternalAudioMode(callId, true)
        const interval = options.feedIntervalMs ?? 60
        const timer = setInterval(() => {
            try {
                const frame = pipeline.pull()
                if (frame && frame.length > 0) this.feed(callId, frame)
            } catch (err) {
                // never throw from a timer: surface and stop cleanly
                this.stopLiveSource(callId)
                this.reportError(err, options.onError)
            }
        }, interval)
        this.lives.set(callId, { timer, pipeline })
    }

    /** Reports an abort without throwing from a timer context. */
    private reportError(err: unknown, onError?: (err: unknown) => void): void {
        try {
            onError?.(err)
        } catch {
            // a failing listener must not mask the original error
        }
        if (!onError) console.warn('[wappmeow-voip-go] source stopped by error:', err)
    }

    /** Pushes live chunk data for a call started with startLiveSource. */
    pushLiveChunk(callId: string, chunk: Float32Array): void {
        const live = this.lives.get(callId)
        if (live) live.pipeline.push(chunk)
    }

    /** Live pipeline stats (bufferedMs, underruns, overruns). */
    liveStats(callId: string): ReturnType<LiveAudioPipeline['stats']> | null {
        return this.lives.get(callId)?.pipeline.stats() ?? null
    }

    /** Stops the live source of a call. */
    stopLiveSource(callId: string): void {
        const live = this.lives.get(callId)
        if (!live) return
        clearInterval(live.timer)
        live.pipeline.close()
        this.lives.delete(callId)
        try {
            this.client.voip.setExternalAudioMode(callId, false)
        } catch {
            // call may already be over
        }
    }

    /**
     * Records a call in stereo WAV @48 kHz float: channel 0 = inbound peer
     * (from `voip_call_inbound_audio` events), channel 1 = the outbound
     * frames this bridge feeds. `on` is the client event subscription.
     */
    recordCall(
        callId: string,
        outPath: string,
        on: (event: 'voip_call_inbound_audio', cb: (ev: { call: { callId: string }; pcm: Float32Array }) => void) => EventSubscription | void
    ): void {
        this.stopRecording(callId)
        const rec = CallRecorder.open(outPath, 48000, 2)
        const sub = on?.('voip_call_inbound_audio', (ev) => {
            if (ev.call.callId === callId && ev.pcm.length > 0) rec.push(REC_INBOUND, ev.pcm, 16000)
        })
        this.recorders.set(callId, { rec, subs: sub ? [sub] : [] })
    }

    /** Internal: tee outbound frames to the recorder channel 1. */
    feed(callId: string, frame: Float32Array): number {
        const active = this.recorders.get(callId)
        if (active && frame.length > 0) active.rec.push(REC_OUTBOUND, frame, 16000)
        return this.client.voip.feedLiveAudio(callId, frame)
    }

    /** Finalizes the recording of a call. */
    stopRecording(callId: string): void {
        const active = this.recorders.get(callId)
        if (!active) return
        for (const sub of active.subs) removeSubscription(sub)
        active.rec.close()
        this.recorders.delete(callId)
    }

    /** Stops everything this bridge owns for a call. */
    stopAll(callId: string): void {
        this.stopFile(callId)
        this.stopLiveSource(callId)
        this.stopRecording(callId)
    }

    /** Stops everything for every call. */
    dispose(): void {
        for (const callId of [...this.playbacks.keys()]) this.stopFile(callId)
        for (const callId of [...this.lives.keys()]) this.stopLiveSource(callId)
        for (const callId of [...this.recorders.keys()]) this.stopRecording(callId)
    }
}
