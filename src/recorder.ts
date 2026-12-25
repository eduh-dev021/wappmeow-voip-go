/**
 * Stereo call recorder: writes a float32 WAV (48 kHz by default) with each
 * channel upsampled from the 16 kHz call engine by the windowed-sinc
 * resampler — left = inbound peer, right = outbound self.
 *
 * @module
 */

import { checkStatus, floatBuf, loadWago } from './core.ts'

/** Recorder channel ids for call recording. */
export const REC_INBOUND = 0
export const REC_OUTBOUND = 1

/** Streaming WAV (IEEE float 32-bit) recorder with per-channel upsampling. */
export class CallRecorder {
    private readonly handle: number
    private closed = false

    private constructor(handle: number) {
        this.handle = handle
    }

    /** Opens outPath with rate (default 48000) and channels (default 2). */
    static open(outPath: string, rate = 48000, channels = 2): CallRecorder {
        const h = checkStatus(loadWago().wago_rec_open(outPath, rate, channels), `wago_rec_open(${outPath})`)
        return new CallRecorder(h)
    }

    /**
     * Appends mono samples (at `srcRate`, the call engine rate 16000 by
     * default) to one channel. Channels are frame-aligned automatically:
     * incomplete frames are held until the other side catches up.
     */
    push(channel: number, samples: Float32Array, srcRate = 16000): void {
        this.assertNotClosed()
        const lib = loadWago()
        const buf = floatBuf(samples.length)
        for (let i = 0; i < samples.length; i++) buf.writeFloatLE(samples[i]!, 4 * i)
        checkStatus(lib.wago_rec_push(this.handle, buf, samples.length, channel, srcRate), 'wago_rec_push')
    }

    /** Finalizes the RIFF header and closes the file. */
    close(): void {
        if (this.closed) return
        this.closed = true
        checkStatus(loadWago().wago_rec_close(this.handle), 'wago_rec_close')
    }

    private assertNotClosed(): void {
        if (this.closed) throw new Error('CallRecorder already closed')
    }
}
