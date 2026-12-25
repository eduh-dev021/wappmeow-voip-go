// Command wago builds libwago.so, the Go audio/video engine behind
// @eduh_dev021/wappmeow-voip-go. Node loads it through koffi (runtime FFI,
// no node-gyp): see the binding/ TypeScript source.
//
// Conventions of the C ABI:
//   - handles are positive ints (0/-1 = invalid)
//   - status returns: >=0 success (length when noted), -1 error (read the
//     message with wago_last_error), -2 end of stream
//   - strings are copied into caller-provided buffers; the return is the
//     copied length, or -1 when the buffer is too small
//   - no function ever blocks: decoders run on goroutines and the pull
//     APIs return whatever is ready
package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"
	"unsafe"

	"wago/internal/audio"
	"wago/internal/dsp"
	"wago/internal/media"
	"wago/internal/video"
)

const wagoVersion = "1.0.0"

// ---- error protocol -------------------------------------------------

var (
	errMu   sync.Mutex
	errMsg  string
	handles sync.Map // int32 -> any (key type must match everywhere)
)

func setError(format string, args ...any) {
	errMu.Lock()
	errMsg = fmt.Sprintf(format, args...)
	errMu.Unlock()
}

func takeError() string {
	errMu.Lock()
	defer errMu.Unlock()
	return errMsg
}

func newHandle(v any) int32 {
	// 31-bit handle ids: always positive (0/-1 are reserved), collision
	// with a recently closed handle just bumps to the next id.
	id := time.Now().UnixNano() & 0x7FFFFFFF
	if id == 0 {
		id = 1
	}
	for {
		if _, loaded := handles.LoadOrStore(int32(id), v); !loaded {
			return int32(id)
		}
		id++
	}
}

func getHandle[T any](id int32) (T, bool) {
	v, ok := handles.Load(id)
	if !ok {
		var zero T
		return zero, false
	}
	t, ok := v.(T)
	return t, ok
}

func dropHandle(id int32) { handles.Delete(id) }

// copyOut copies bytes into a C buffer; returns -1 when cap is too small.
func copyOut(dst unsafe.Pointer, cap int, b []byte) int {
	if len(b)+1 > cap {
		return -1
	}
	// NUL-terminate so koffi can read it as a C string.
	out := unsafe.Slice((*byte)(dst), cap)
	copy(out, b)
	out[len(b)] = 0
	return len(b)
}

// ---- lifecycle ------------------------------------------------------

//export wago_version
func wago_version(dst unsafe.Pointer, cap C.int) C.int {
	return C.int(copyOut(dst, int(cap), []byte(wagoVersion)))
}

//export wago_ffmpeg_ok
func wago_ffmpeg_ok() C.int {
	if err := media.CheckFfmpeg(); err != nil {
		setError("%s", err)
		return 0
	}
	return 1
}

//export wago_last_error
func wago_last_error(dst unsafe.Pointer, cap C.int) C.int {
	msg := takeError()
	if msg == "" {
		msg = "no error"
	}
	return C.int(copyOut(dst, int(cap), []byte(msg)))
}

//export wago_shutdown
func wago_shutdown() {
	handles.Range(func(k, v any) bool {
		switch t := v.(type) {
		case *audio.Decoder:
			t.Close()
		case *audio.WireDecoder:
			t.Close()
		case *audio.LivePipeline:
			// nothing to stop
		case *video.LiveEncoder:
			t.Close()
		case *audio.Recorder:
			_ = t.Close()
		}
		handles.Delete(k)
		return true
	})
}

func goString(p *C.char) string {
	if p == nil {
		return ""
	}
	return C.GoString(p)
}

// ---- HD decode sessions ----------------------------------------------

//export wago_audio_open
func wago_audio_open(path *C.char, optsJson *C.char, info unsafe.Pointer, cap C.int) C.int {
	dec, err := audio.OpenDecoder(goString(path), []byte(goString(optsJson)))
	if err != nil {
		setError("audio_open: %s", err)
		return -1
	}
	infoJson, _ := json.Marshal(map[string]any{
		"durationSec":    dec.Info.DurationSec,
		"sourceRate":     dec.Info.AudioRate,
		"sourceChannels": dec.Info.AudioCh,
		"decodeRate":     dec.Opts.DecodeRate,
	})
	n := copyOut(info, int(cap), infoJson)
	if n < 0 {
		dec.Close()
		setError("audio_open: info buffer too small")
		return -1
	}
	return C.int(newHandle(dec))
}

//export wago_audio_read_f32
func wago_audio_read_f32(h C.int, out *C.float, max C.int) C.int {
	dec, ok := getHandle[*audio.Decoder](int32(h))
	if !ok {
		setError("audio_read: invalid handle %d", int32(h))
		return -1
	}
	buf := unsafe.Slice((*float32)(unsafe.Pointer(out)), int(max))
	return C.int(dec.ReadFloat(buf))
}

//export wago_audio_close
func wago_audio_close(h C.int) {
	if dec, ok := getHandle[*audio.Decoder](int32(h)); ok {
		dec.Close()
	}
	dropHandle(int32(h))
}

// ---- wire sessions (48k stereo decode -> engine-rate mono) ------------

//export wago_wire_open
func wago_wire_open(path *C.char, optsJson *C.char, info unsafe.Pointer, cap C.int) C.int {
	w, err := audio.OpenWireDecoder(goString(path), []byte(goString(optsJson)))
	if err != nil {
		setError("wire_open: %s", err)
		return -1
	}
	infoJson, _ := json.Marshal(map[string]any{
		"durationSec": w.Info().DurationSec,
		"sourceRate":  w.Info().AudioRate,
		"engineRate":  w.EngineRate(),
	})
	n := copyOut(info, int(cap), infoJson)
	if n < 0 {
		w.Close()
		setError("wire_open: info buffer too small")
		return -1
	}
	return C.int(newHandle(w))
}

//export wago_wire_read_mono
func wago_wire_read_mono(h C.int, out *C.float, max C.int) C.int {
	w, ok := getHandle[*audio.WireDecoder](int32(h))
	if !ok {
		setError("wire_read: invalid handle %d", int32(h))
		return -1
	}
	buf := unsafe.Slice((*float32)(unsafe.Pointer(out)), int(max))
	return C.int(w.ReadMono(buf))
}

//export wago_wire_close
func wago_wire_close(h C.int) {
	if w, ok := getHandle[*audio.WireDecoder](int32(h)); ok {
		w.Close()
	}
	dropHandle(int32(h))
}

// ---- one-shot resample / DSP / meter ----------------------------------

//export wago_resample_f32
func wago_resample_f32(in *C.float, inLen C.int, inRate C.int, outRate C.int, quality C.int, out *C.float, maxOut C.int) C.int {
	if inLen <= 0 {
		return 0
	}
	src := unsafe.Slice((*float32)(unsafe.Pointer(in)), int(inLen))
	dst := unsafe.Slice((*float32)(unsafe.Pointer(out)), int(maxOut))
	res := dsp.ResampleBuffer(src, int(inRate), int(outRate), int(quality))
	if len(res) > len(dst) {
		setError("resample: output needs %d samples, buffer has %d", len(res), len(dst))
		return -1
	}
	copy(dst, res)
	return C.int(len(res))
}

//export wago_dsp_apply
func wago_dsp_apply(buf *C.float, len C.int, channels C.int, rate C.int, optsJson *C.char) C.int {
	b := unsafe.Slice((*float32)(unsafe.Pointer(buf)), int(len))
	if _, err := dsp.ApplyDsp(b, int(channels), int(rate), []byte(goString(optsJson))); err != nil {
		setError("dsp_apply: %s", err)
		return -1
	}
	return 0
}

//export wago_meter_f32
func wago_meter_f32(in *C.float, len C.int, channels C.int, dst unsafe.Pointer, cap C.int) C.int {
	b := unsafe.Slice((*float32)(unsafe.Pointer(in)), int(len))
	m := dsp.Meter(b, int(channels), 0)
	j, _ := json.Marshal(m)
	n := copyOut(dst, int(cap), j)
	if n < 0 {
		setError("meter: buffer too small")
		return -1
	}
	return C.int(n)
}

// ---- live pipeline -----------------------------------------------------

//export wago_live_open
func wago_live_open(optsJson *C.char, info unsafe.Pointer, cap C.int) C.int {
	p := audio.NewLivePipeline([]byte(goString(optsJson)))
	infoJson, _ := json.Marshal(map[string]any{
		"engineRate":   p.EngineRate(),
		"frameSamples": p.FrameLen(),
	})
	n := copyOut(info, int(cap), infoJson)
	if n < 0 {
		setError("live_open: info buffer too small")
		return -1
	}
	return C.int(newHandle(p))
}

//export wago_live_push
func wago_live_push(h C.int, data *C.float, len C.int) C.int {
	p, ok := getHandle[*audio.LivePipeline](int32(h))
	if !ok {
		setError("live_push: invalid handle %d", int32(h))
		return -1
	}
	if len > 0 {
		b := unsafe.Slice((*float32)(unsafe.Pointer(data)), int(len))
		p.Push(b)
	}
	return 0
}

//export wago_live_pull
func wago_live_pull(h C.int, out *C.float, max C.int) C.int {
	p, ok := getHandle[*audio.LivePipeline](int32(h))
	if !ok {
		setError("live_pull: invalid handle %d", int32(h))
		return -1
	}
	buf := unsafe.Slice((*float32)(unsafe.Pointer(out)), int(max))
	n, _ := p.Pull(buf)
	return C.int(n)
}

//export wago_live_stats
func wago_live_stats(h C.int, dst unsafe.Pointer, cap C.int) C.int {
	p, ok := getHandle[*audio.LivePipeline](int32(h))
	if !ok {
		setError("live_stats: invalid handle %d", int32(h))
		return -1
	}
	j, _ := json.Marshal(p.Stats())
	n := copyOut(dst, int(cap), j)
	if n < 0 {
		setError("live_stats: buffer too small")
		return -1
	}
	return C.int(n)
}

//export wago_live_close
func wago_live_close(h C.int) {
	dropHandle(int32(h))
}

// ---- file encode / video -----------------------------------------------

//export wago_audio_encode
func wago_audio_encode(in, out, optsJson *C.char) C.int {
	if err := audio.EncodeFile(goString(in), goString(out), []byte(goString(optsJson))); err != nil {
		setError("audio_encode: %s", err)
		return -1
	}
	return 0
}

//export wago_video_info
func wago_video_info(path *C.char, dst unsafe.Pointer, cap C.int) C.int {
	info, err := media.Probe(goString(path))
	if err != nil {
		setError("video_info: %s", err)
		return -1
	}
	j, _ := json.Marshal(info)
	n := copyOut(dst, int(cap), j)
	if n < 0 {
		setError("video_info: buffer too small")
		return -1
	}
	return C.int(n)
}

//export wago_video_encode
func wago_video_encode(in, out, optsJson *C.char) C.int {
	if err := video.EncodeFile(goString(in), goString(out), []byte(goString(optsJson))); err != nil {
		setError("video_encode: %s", err)
		return -1
	}
	return 0
}

//export wago_video_extract
func wago_video_extract(in, outDir, optsJson *C.char, outCount *C.int) C.int {
	n, err := video.ExtractFrames(goString(in), goString(outDir), []byte(goString(optsJson)))
	if err != nil {
		setError("video_extract: %s", err)
		return -1
	}
	*outCount = C.int(n)
	return 0
}

// ---- live video encoder --------------------------------------------------

//export wago_vlive_open
func wago_vlive_open(optsJson *C.char, info unsafe.Pointer, cap C.int) C.int {
	enc, err := video.OpenLiveEncoder([]byte(goString(optsJson)))
	if err != nil {
		setError("vlive_open: %s", err)
		return -1
	}
	infoJson, _ := json.Marshal(map[string]any{
		"frameBytes":  enc.FrameBytes(),
		"width":       enc.Width(),
		"height":      enc.Height(),
		"pixelFormat": enc.PixelFormat(),
	})
	n := copyOut(info, int(cap), infoJson)
	if n < 0 {
		enc.Close()
		setError("vlive_open: info buffer too small")
		return -1
	}
	return C.int(newHandle(enc))
}

//export wago_vlive_push
func wago_vlive_push(h C.int, data unsafe.Pointer, dataLen C.int) C.int {
	enc, ok := getHandle[*video.LiveEncoder](int32(h))
	if !ok {
		setError("vlive_push: invalid handle %d", int32(h))
		return -1
	}
	var chunk []byte
	if dataLen > 0 {
		src := unsafe.Slice((*byte)(data), int(dataLen))
		chunk = make([]byte, len(src))
		copy(chunk, src)
	}
	if err := enc.PushFrame(chunk); err != nil {
		setError("vlive_push: %s", err)
		return -1
	}
	return 0
}

//export wago_vlive_read
func wago_vlive_read(h C.int, out unsafe.Pointer, max C.int) C.int {
	enc, ok := getHandle[*video.LiveEncoder](int32(h))
	if !ok {
		setError("vlive_read: invalid handle %d", int32(h))
		return -1
	}
	chunk, state := enc.ReadEncoded()
	if state == 0 {
		return 0 // nothing ready yet — caller polls
	}
	if state == 2 {
		return -2
	}
	if len(chunk) > int(max) {
		// return the needed size so the caller can retry with a bigger buffer
		setError("vlive_read: need %d bytes, buffer has %d", len(chunk), int(max))
		return C.int(-len(chunk))
	}
	dst := unsafe.Slice((*byte)(out), int(max))
	copy(dst, chunk)
	return C.int(len(chunk))
}

//export wago_vlive_done
func wago_vlive_done(h C.int) C.int {
	enc, ok := getHandle[*video.LiveEncoder](int32(h))
	if !ok {
		setError("vlive_done: invalid handle %d", int32(h))
		return -1
	}
	if enc.IsEnded() {
		return 1
	}
	return 0
}

//export wago_vlive_close
func wago_vlive_close(h C.int) {
	if enc, ok := getHandle[*video.LiveEncoder](int32(h)); ok {
		enc.Close()
	}
	dropHandle(int32(h))
}

// ---- recorder ---------------------------------------------------------

//export wago_rec_open
func wago_rec_open(path *C.char, rate C.int, channels C.int) C.int {
	r, err := audio.OpenRecorder(goString(path), int(rate), int(channels))
	if err != nil {
		setError("rec_open: %s", err)
		return -1
	}
	return C.int(newHandle(r))
}

//export wago_rec_push
func wago_rec_push(h C.int, data *C.float, len C.int, ch C.int, srcRate C.int) C.int {
	r, ok := getHandle[*audio.Recorder](int32(h))
	if !ok {
		setError("rec_push: invalid handle %d", int32(h))
		return -1
	}
	if len <= 0 {
		return 0
	}
	b := unsafe.Slice((*float32)(unsafe.Pointer(data)), int(len))
	if err := r.PushChunk(int(ch), b, int(srcRate)); err != nil {
		setError("rec_push: %s", err)
		return -1
	}
	return 0
}

//export wago_rec_close
func wago_rec_close(h C.int) C.int {
	r, ok := getHandle[*audio.Recorder](int32(h))
	if !ok {
		setError("rec_close: invalid handle %d", int32(h))
		return -1
	}
	dropHandle(int32(h))
	if err := r.Close(); err != nil {
		setError("rec_close: %s", err)
		return -1
	}
	return 0
}

func main() {} // required for c-shared builds
