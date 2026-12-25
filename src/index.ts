/**
 * @eduh_dev021/wappmeow-voip-go — Go-powered audio/video engine for
 * @eduh_dev021/wappmeow-voip, loaded through koffi (runtime FFI, no
 * node-gyp).
 *
 * ```ts
 * import { WireDecoder, LiveAudioPipeline, encodeVideo, VoipGoBridge } from '@eduh_dev021/wappmeow-voip-go'
 * ```
 *
 * @module
 */

export {
    QUALITY,
    PRESETS
} from './types.ts'
export type {
    AgcOptions,
    AudioDecodeOptions,
    AudioEncodeOptions,
    AudioInfo,
    DspOptions,
    ExtractFramesOptions,
    LivePipelineOptions,
    LiveStats,
    MeterResult,
    QualityLevel,
    VideoEncodeOptions,
    VideoInfo,
    VideoLiveOptions
} from './types.ts'

export { AudioDecoder, WireDecoder, applyDsp, encodeAudio, meter, resampleBuffer } from './audio.ts'
export { LiveAudioPipeline } from './live.ts'
export { CallRecorder, REC_INBOUND, REC_OUTBOUND } from './recorder.ts'
export { VideoLiveEncoder, encodeVideo, extractFrames, videoInfo } from './video.ts'
export {
    WagoError,
    ffmpegAvailable,
    loadWago,
    resolveLibPath,
    wagoVersion
} from './core.ts'
export { VoipGoBridge } from './bridge.ts'
export type { EventSubscription, LiveSourceOptions, PlayFileOptions, VoipClientLike } from './bridge.ts'
