package audio

import (
	"encoding/json"
	"sync"

	"wago/internal/dsp"
)

// LiveOptions is the JSON contract for wago_live_open.
type LiveOptions struct {
	EngineRate int `json:"engine_rate"` // wire rate (default 16000)
	FrameMs    int `json:"frame_ms"`    // pull frame size (default 60)
	Quality    int `json:"quality"`     // resampler quality 0/1/2
	// Push defaults for sources that do not declare their own.
	PushRate    int `json:"push_rate"`    // default 48000
	PushChannel int `json:"push_channel"` // channels per push chunk (1|2)
	// FillSilence makes pull() emit silence frames on underrun so the
	// downstream engine clock never stalls.
	FillSilence bool `json:"fill_silence"`
	AGC         *struct {
		TargetRms float64 `json:"target_rms"`
		MaxGainDb float64 `json:"max_gain_db"`
		AttackMs  float64 `json:"attack_ms"`
		ReleaseMs float64 `json:"release_ms"`
	} `json:"agc"`
	SoftClip bool `json:"soft_clip"`
}

// LiveStats is the JSON snapshot returned by wago_live_stats.
type LiveStats struct {
	BufferedMs float64 `json:"bufferedMs"`
	Pushed     int64   `json:"pushedSamples"`
	Pulled     int64   `json:"pulledSamples"`
	Underruns  int64   `json:"underruns"`
	Overruns   int64   `json:"overruns"`
	Pushes     int64   `json:"pushes"`
	EOF        bool    `json:"eof"`
}

// LivePipeline is the live call path: push chunks at any rate (mono or
// interleaved stereo), it downmixes, resamples with the windowed-sinc
// engine, optionally AGCs, and serves fixed engine-rate frames for
// client.voip.feedLiveAudio through a bounded jitter buffer.
type LivePipeline struct {
	mu       sync.Mutex
	ring     []float32
	rate     int
	frameMs  int
	frameLen int
	maxBuf   int

	resampler *dsp.Resampler
	agc       *dsp.AGC

	pushRate    int
	pushChannel int
	fillSilence bool
	eof         bool

	pushed  int64
	pulled  int64
	underr  int64
	overrun int64
	pushes  int64
}

// NewLivePipeline builds a live pipeline from JSON options.
func NewLivePipeline(optsRaw []byte) *LivePipeline {
	var opts LiveOptions
	if len(optsRaw) > 0 {
		_ = json.Unmarshal(optsRaw, &opts)
	}
	if opts.EngineRate <= 0 {
		opts.EngineRate = 16000
	}
	if opts.FrameMs <= 0 {
		opts.FrameMs = 60
	}
	if opts.Quality < 0 || opts.Quality > 2 {
		opts.Quality = QualityHQ
	}
	if opts.PushRate <= 0 {
		opts.PushRate = 48000
	}
	if opts.PushChannel != 1 && opts.PushChannel != 2 {
		opts.PushChannel = 1
	}
	p := &LivePipeline{
		rate:        opts.EngineRate,
		frameMs:     opts.FrameMs,
		frameLen:    opts.EngineRate * opts.FrameMs / 1000,
		maxBuf:      opts.EngineRate * 3 / 2, // 1.5 s hard cap
		resampler:   dsp.NewResampler(opts.PushRate, opts.EngineRate, opts.Quality),
		pushRate:    opts.PushRate,
		pushChannel: opts.PushChannel,
		fillSilence: opts.FillSilence,
	}
	if opts.AGC != nil {
		p.agc = dsp.NewAGC(
			opts.AGC.TargetRms,
			opts.AGC.MaxGainDb,
			opts.AGC.AttackMs,
			opts.AGC.ReleaseMs,
			opts.EngineRate,
			opts.SoftClip,
		)
	}
	return p
}

// Push consumes a chunk of interleaved samples at pushRate/pushChannel.
// Overrun (buffer at cap) silently drops the oldest samples and counts it.
func (p *LivePipeline) Push(in []float32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pushes++

	mono := in
	if p.pushChannel == 2 {
		mono = dsp.DownmixStereo(in)
	}
	p.resampler.Write(mono)
	pumped := make([]float32, 4096)
	for {
		n := p.resampler.Read(pumped)
		if n == 0 {
			break
		}
		if p.agc != nil {
			p.agc.Process(pumped[:n])
		}
		p.ring = append(p.ring, pumped[:n]...)
	}
	p.pushed += int64(len(mono))

	if len(p.ring) > p.maxBuf {
		overflow := len(p.ring) - p.maxBuf
		copy(p.ring, p.ring[overflow:])
		p.ring = p.ring[:p.maxBuf]
		p.overrun++
	}
}

// PushSilence marks the source idle: nothing pushed, but pull keeps the
// frame clock alive with silence when fillSilence is on.
func (p *LivePipeline) PushSilence() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pushes++
}

// SetEOF stops silence filling after the last buffered samples drain.
func (p *LivePipeline) SetEOF() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.eof = true
}

// Pull returns one frame (frameLen samples). ok=false when the buffer is
// dry (and fillSilence is off) or after EOF drain.
func (p *LivePipeline) Pull(out []float32) (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(out) < p.frameLen {
		return 0, false
	}
	available := len(p.ring)
	if available < p.frameLen {
		if p.fillSilence && !(p.eof && available == 0) {
			// underrun: emit a comfort silence frame to hold the clock
			clear(out[:p.frameLen])
			p.underr++
			p.pulled += int64(p.frameLen)
			return p.frameLen, true
		}
		if available == 0 {
			return 0, false
		}
		clear(out[:p.frameLen])
		copy(out[:available], p.ring[:available])
		p.ring = p.ring[:0]
		p.underr++
		p.pulled += int64(p.frameLen)
		return p.frameLen, true
	}
	copy(out[:p.frameLen], p.ring[:p.frameLen])
	p.ring = p.ring[p.frameLen:]
	p.pulled += int64(p.frameLen)
	return p.frameLen, true
}

// BufferedMs reports the buffered duration.
func (p *LivePipeline) BufferedMs() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return float64(len(p.ring)) / float64(p.rate) * 1000
}

// Stats returns a LiveStats snapshot.
func (p *LivePipeline) Stats() LiveStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return LiveStats{
		BufferedMs: float64(len(p.ring)) / float64(p.rate) * 1000,
		Pushed:     p.pushed,
		Pulled:     p.pulled,
		Underruns:  p.underr,
		Overruns:   p.overrun,
		Pushes:     p.pushes,
		EOF:        p.eof,
	}
}

// FrameLen is the fixed pull frame size in samples.
func (p *LivePipeline) FrameLen() int { return p.frameLen }

// EngineRate is the wire sample rate.
func (p *LivePipeline) EngineRate() int { return p.rate }
