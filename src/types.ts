/**
 * Option types and quality presets of the Go audio/video engine.
 *
 * @module
 */

/** Resampler / decoder filter quality. */
export const QUALITY = Object.freeze({
    /** 32 taps, 1024 phases — low CPU. */
    FAST: 0,
    /** 64 taps, 2048 phases — default. */
    HQ: 1,
    /** 128 taps, 4096 phases — studio grade. */
    MAX: 2
} as const)

export type QualityLevel = (typeof QUALITY)[keyof typeof QUALITY]

/** Options for the HD file decoder (`wago_audio_open`). */
export interface AudioDecodeOptions {
    /** Float pipeline decode rate (default 48000). */
    decode_rate?: number
    /** Engine (mono output) rate for wire sessions (default 16000). */
    engine_rate?: number
    /** Filter quality 0|1|2 (default 1). */
    quality?: number
    /** Streaming AGC on the engine-rate signal. */
    agc?: AgcOptions
    /** Soft limiter (tanh knee) instead of hard clipping. */
    soft_clip?: boolean
}

export interface AgcOptions {
    /** Linear RMS target (0.1 = -20 dBFS). */
    target_rms?: number
    /** Maximum amplification in dB (default 12). */
    max_gain_db?: number
    /** Gain rise time in ms (default 10). */
    attack_ms?: number
    /** Gain fall time in ms (default 250). */
    release_ms?: number
}

/** Options for `encodeAudio`. */
export interface AudioEncodeOptions {
    /** "opus" (default) | "flac" | "wav" | "m4a". */
    format?: 'opus' | 'flac' | 'wav' | 'm4a'
    rate?: number
    channels?: number
    /** bits/s (default 256000). */
    bitrate?: number
    /** VBR for opus (default true). */
    vbr?: boolean
}

/** One-shot buffer DSP chain (`applyDsp`). */
export interface DspOptions {
    /** Static gain in dB. */
    gain_db?: number
    normalize?: {
        /** Linear peak target, e.g. 0.95. */
        peak_target?: number
    }
    agc?: AgcOptions
    /** Soft-clip with a tanh knee above -1 dBFS. */
    soft_clip?: boolean
}

/** Meter result in dBFS. */
export interface MeterResult {
    rms_db: number
    peak_db: number
    silent: boolean
    samples: number
    channels: number
}

/** Live pipeline options (`wago_live_open`). */
export interface LivePipelineOptions {
    /** Wire rate (default 16000, the WhatsApp MLow engine rate). */
    engine_rate?: number
    /** Pull frame size in ms (default 60). */
    frame_ms?: number
    quality?: number
    /** Default push source rate (default 48000). */
    push_rate?: number
    /** Default push channels: 1 | 2 (default 1). */
    push_channel?: number
    /** Emit silence frames on underrun so the clock never stalls (default true). */
    fill_silence?: boolean
    agc?: AgcOptions
    soft_clip?: boolean
}

export interface LiveStats {
    bufferedMs: number
    pushedSamples: number
    pulledSamples: number
    underruns: number
    overruns: number
    pushes: number
    eof: boolean
}

/** Options for `encodeVideo` (H.264). */
export interface VideoEncodeOptions {
    /** libx264 CRF: 0 = lossless, 14–18 visually lossless (default 14). */
    crf?: number
    /** Target bitrate in bits/s (overrides CRF). */
    bitrate?: number
    /** ultrafast..veryslow (default "slow"). */
    preset?: string
    /** baseline | main | high | high10 | ... (default "high"). */
    profile?: string
    /** Default "yuv420p" (maximum player compatibility). */
    pix_fmt?: string
    /** Cap the frame rate (0 keeps the source). */
    fps?: number
    /** Target width (keeps the aspect when only one is given). */
    width?: number
    height?: number
    /** Seconds between keyframes (default 2). */
    gop_seconds?: number
    /** x264 tune: film | animation | grain | stillimage | zerolatency... */
    tune?: string
    /** "copy" (default) | "aac" | "none". */
    audio_codec?: 'copy' | 'aac' | 'none'
    /** AAC bitrate when re-encoding (default 256000). */
    audio_bitrate?: number
    /** Apply +faststart on mp4 (default true). */
    faststart?: boolean
}

/** Options for `extractFrames`. */
export interface ExtractFramesOptions {
    /** "jpg" (default) | "png". */
    format?: 'jpg' | 'png'
    /** JPEG quality 2..31, lower is better (default 2). */
    quality?: number
    /** Frames per second to extract (0 = every frame). */
    fps?: number
    max_frames?: number
    width?: number
    height?: number
}

/** Options for the live H.264 encoder. */
export interface VideoLiveOptions {
    width: number
    height: number
    /** Default 30. */
    fps?: number
    /** Raw frame format pushed from Node: "bgr24" (default) | "rgb24" | "yuv420p" | "gray". */
    pixel_format?: 'bgr24' | 'rgb24' | 'yuv420p' | 'gray'
    /** CRF (default 18) or bitrate for live. */
    crf?: number
    bitrate?: number
    /** Default "veryfast" — live encoding must keep up with the fps. */
    preset?: string
    /** Default "high"; "baseline" for maximum compatibility. */
    profile?: string
    /** Seconds between keyframes (default 1). */
    gop_seconds?: number
    /** e.g. "zerolatency" for live relay. */
    tune?: string
}

export interface VideoInfo {
    durationSec: number
    hasAudio: boolean
    hasVideo: boolean
    audioRate: number
    audioChannels: number
    videoCodec: string
    width: number
    height: number
    fps: number
    bitrate: number
}

/** Decoder info returned by open calls. */
export interface AudioInfo {
    durationSec: number
    sourceRate?: number
    sourceChannels?: number
    decodeRate?: number
    engineRate?: number
}

/**
 * Maximum-quality presets used by the helpers when no overrides are given.
 */
export const PRESETS = Object.freeze({
    /** Opus 48 kHz stereo 256 kbps VBR — the highest bitrate WhatsApp accepts for audio notes. */
    AUDIO_MAX: Object.freeze({
        format: 'opus' as const,
        rate: 48000,
        channels: 2,
        bitrate: 256000,
        vbr: true
    }),
    /** H.264 high profile, CRF 14 (visually lossless), slow preset. */
    VIDEO_MAX: Object.freeze({
        crf: 14,
        preset: 'slow' as const,
        profile: 'high' as const,
        pix_fmt: 'yuv420p' as const
    }),
    /** Live H.264 tuned for real-time relays. */
    VIDEO_LIVE: Object.freeze({
        crf: 18,
        preset: 'veryfast' as const,
        profile: 'high' as const,
        gop_seconds: 1,
        tune: 'zerolatency' as const
    })
} as const)
