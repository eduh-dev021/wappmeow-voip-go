// Package audio implements the wago audio plane: HD file decoding through
// ffmpeg pipes (48 kHz stereo float, no 16-bit intermediate), the "wire"
// path that turns any source into engine-rate mono float at studio quality,
// and max-quality file encoding (Opus 256k VBR / FLAC / WAV / AAC).
package audio

import (
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"time"

	"wago/internal/dsp"
	"wago/internal/media"
)

// DecodeQuality mirrors dsp.Quality* levels.
const (
	QualityFast = dsp.QualityFast
	QualityHQ   = dsp.QualityHQ
	QualityMax  = dsp.QualityMax
)

// DecodeOptions is the JSON contract for wago_audio_open / open_wire.
type DecodeOptions struct {
	// DecodeRate is the float pipeline rate (default 48000).
	DecodeRate int `json:"decode_rate"`
	// EngineRate is the mono output rate for the wire path (default 16000,
	// matching the WhatsApp MLow call engine).
	EngineRate int `json:"engine_rate"`
	// Quality: 0 fast, 1 HQ (default), 2 max.
	Quality int `json:"quality"`
	// AGC options applied on the engine-rate mono signal.
	AGC *struct {
		TargetRms float64 `json:"target_rms"`
		MaxGainDb float64 `json:"max_gain_db"`
		AttackMs  float64 `json:"attack_ms"`
		ReleaseMs float64 `json:"release_ms"`
	} `json:"agc"`
	SoftClip bool `json:"soft_clip"`
}

func normalizeDecodeOptions(raw []byte) DecodeOptions {
	var opts DecodeOptions
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &opts)
	}
	if opts.DecodeRate <= 0 {
		opts.DecodeRate = 48000
	}
	if opts.EngineRate <= 0 {
		opts.EngineRate = 16000
	}
	if opts.Quality < 0 || opts.Quality > 2 {
		opts.Quality = QualityHQ
	}
	return opts
}

// Decoder is a streaming decode session of one input (file or URL) at
// DecodeRate stereo (or mono when the source is mono) float PCM.
//
// ffmpeg writes raw f32le into a pipe read by a goroutine; ReadFloat pulls
// whatever is already available and never blocks.
type Decoder struct {
	proc    *media.StreamingProc
	Info    *media.ProbeInfo
	Opts    DecodeOptions
	mu      sync.Mutex
	pending []byte // partial samples across reads
	eof     bool
	err     error
}

// OpenDecoder starts an HD decode session of path (any container/codec the
// host ffmpeg supports, URLs included).
func OpenDecoder(path string, optsRaw []byte) (*Decoder, error) {
	opts := normalizeDecodeOptions(optsRaw)
	info, err := media.Probe(path)
	if err != nil {
		return nil, err
	}
	if !info.HasAudio {
		return nil, fmt.Errorf("%s has no audio stream", path)
	}
	proc, err := media.StartStreaming([]string{
		"-hide_banner", "-loglevel", "error",
		"-i", path,
		"-vn",
		"-ac", "2",
		"-ar", fmt.Sprintf("%d", opts.DecodeRate),
		"-acodec", "pcm_f32le",
		"-f", "f32le",
		"pipe:1",
	})
	if err != nil {
		return nil, err
	}
	return &Decoder{proc: proc, Info: info, Opts: opts}, nil
}

// ReadFloat copies up to maxSamples interleaved float samples into out.
// Returns n>0 samples, 0 = no data yet (keep polling), -1 = error,
// -2 = EOF and drained. Never blocks.
func (d *Decoder) ReadFloat(out []float32) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return -1
	}
	for {
		if len(d.pending) >= 4 {
			n := len(d.pending) / 4
			if n > len(out) {
				n = len(out)
			}
			for i := 0; i < n; i++ {
				bits := uint32(d.pending[i*4]) | uint32(d.pending[i*4+1])<<8 |
					uint32(d.pending[i*4+2])<<16 | uint32(d.pending[i*4+3])<<24
				out[i] = math.Float32frombits(bits)
			}
			d.pending = d.pending[n*4:]
			return n
		}
		if d.eof {
			return -2
		}
		chunk, state := d.proc.TryRead()
		switch state {
		case media.TryEmpty:
			return 0 // ffmpeg still warming up — caller polls
		case media.TryEOF:
			d.eof = true
			if err := d.proc.Err(); err != nil {
				d.err = err
				return -1
			}
			continue // pending is drained above
		}
		d.pending = append(d.pending, chunk...)
	}
}

// WireDecoder is the call-path session: HD decode at 48 kHz stereo followed
// by a pure-Go downmix + windowed-sinc resample (+ optional AGC) to
// engine-rate mono float — the highest-quality route into
// client.voip.feedLiveAudio / loadAudio.
type WireDecoder struct {
	dec        *Decoder
	resampler  *dsp.Resampler
	agc        *dsp.AGC
	mu         sync.Mutex
	err        error
	srcRate    int
	engineRate int
	inbuf      []float32
	eofDone    bool // flush happened; serve leftovers then report -2 forever
}

// OpenWireDecoder starts the wire session for path.
func OpenWireDecoder(path string, optsRaw []byte) (*WireDecoder, error) {
	opts := normalizeDecodeOptions(optsRaw)
	dec, err := OpenDecoder(path, optsRaw)
	if err != nil {
		return nil, err
	}
	w := &WireDecoder{
		dec:        dec,
		resampler:  dsp.NewResampler(opts.DecodeRate, opts.EngineRate, opts.Quality),
		srcRate:    opts.DecodeRate,
		engineRate: opts.EngineRate,
	}
	if opts.AGC != nil {
		w.agc = dsp.NewAGC(
			opts.AGC.TargetRms,
			opts.AGC.MaxGainDb,
			opts.AGC.AttackMs,
			opts.AGC.ReleaseMs,
			opts.EngineRate,
			opts.SoftClip,
		)
	}
	return w, nil
}

// Info exposes the probe result of the source.
func (w *WireDecoder) Info() *media.ProbeInfo { return w.dec.Info }

// EngineRate is the mono wire output rate.
func (w *WireDecoder) EngineRate() int { return w.engineRate }

// ReadMono produces up to len(out) engine-rate mono samples.
// Same return contract as Decoder.ReadFloat.
func (w *WireDecoder) ReadMono(out []float32) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return -1
	}
	// leftovers from the final flush go first
	if len(w.inbuf) > 0 {
		n := copy(out, w.inbuf)
		w.inbuf = w.inbuf[n:]
		return n
	}
	// the flush runs exactly once: calling Resampler.Flush() again pads
	// the window with more zeros and would synthesize an infinite tail
	if w.eofDone {
		return -2
	}
	for {
		n := w.resampler.Read(out)
		if n > 0 {
			if w.agc != nil {
				w.agc.Process(out[:n])
			}
			return n
		}
		// feed the resampler with more decoded stereo
		const chunkSamples = 8192 // stereo interleaved
		in := make([]float32, chunkSamples)
		got := w.dec.ReadFloat(in)
		if got < 0 {
			if got == -1 {
				w.err = w.dec.proc.Err()
				if w.err == nil {
					w.err = fmt.Errorf("decode failed")
				}
				return -1
			}
			// EOF: flush the resampler tail once and serve it
			w.eofDone = true
			tail := w.resampler.Flush()
			if len(tail) == 0 {
				return -2
			}
			w.inbuf = tail
			n := copy(out, w.inbuf)
			w.inbuf = w.inbuf[n:]
			if w.agc != nil {
				w.agc.Process(out[:n])
			}
			return n
		}
		if got == 0 {
			return 0 // nothing decoded yet — caller retries
		}
		mono := dsp.DownmixStereo(in[:got])
		w.resampler.Write(mono)
	}
}

func (w *WireDecoder) close() {
	w.dec.Close()
}

// Close releases the ffmpeg process.
func (w *WireDecoder) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.close()
}

// Close stops the decoder process.
func (d *Decoder) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.proc.Kill()
}

// EncodeOptions is the JSON contract for wago_audio_encode.
type EncodeOptions struct {
	Format   string `json:"format"` // "opus" | "flac" | "wav" | "m4a"
	Rate     int    `json:"rate"`
	Channels int    `json:"channels"`
	Bitrate  int    `json:"bitrate"`
	VBR      bool   `json:"vbr"`
}

// EncodeFile re-encodes any input into a max-quality audio file.
// Defaults: opus 48 kHz stereo 256 kbps VBR (libopus).
func EncodeFile(in, out string, optsRaw []byte) error {
	var opts EncodeOptions
	if len(optsRaw) > 0 {
		if err := json.Unmarshal(optsRaw, &opts); err != nil {
			return err
		}
	}
	if opts.Rate <= 0 {
		opts.Rate = 48000
	}
	if opts.Channels <= 0 {
		opts.Channels = 2
	}
	if opts.Bitrate <= 0 {
		opts.Bitrate = 256000
	}
	switch opts.Format {
	case "opus", "":
		args := []string{
			"-hide_banner", "-loglevel", "error", "-y",
			"-i", in,
			"-vn",
			"-c:a", "libopus",
			"-b:a", fmt.Sprintf("%d", opts.Bitrate),
			"-ar", fmt.Sprintf("%d", opts.Rate),
			"-ac", fmt.Sprintf("%d", opts.Channels),
			"-f", "ogg",
		}
		if opts.VBR {
			args = append(args, "-vbr", "on")
		}
		args = append(args, out)
		return media.Run(args, 10*time.Minute)
	case "flac":
		return media.Run([]string{
			"-hide_banner", "-loglevel", "error", "-y",
			"-i", in, "-vn",
			"-c:a", "flac", "-compression_level", "12",
			"-ar", fmt.Sprintf("%d", opts.Rate),
			"-ac", fmt.Sprintf("%d", opts.Channels),
			out,
		}, 10*time.Minute)
	case "wav":
		return media.Run([]string{
			"-hide_banner", "-loglevel", "error", "-y",
			"-i", in, "-vn",
			"-c:a", "pcm_s32le",
			"-ar", fmt.Sprintf("%d", opts.Rate),
			"-ac", fmt.Sprintf("%d", opts.Channels),
			out,
		}, 10*time.Minute)
	case "m4a":
		return media.Run([]string{
			"-hide_banner", "-loglevel", "error", "-y",
			"-i", in, "-vn",
			"-c:a", "aac", "-b:a", fmt.Sprintf("%d", opts.Bitrate*2),
			"-ar", fmt.Sprintf("%d", opts.Rate),
			"-ac", fmt.Sprintf("%d", opts.Channels),
			out,
		}, 10*time.Minute)
	default:
		return fmt.Errorf("unsupported format %q (opus|flac|wav|m4a)", opts.Format)
	}
}
