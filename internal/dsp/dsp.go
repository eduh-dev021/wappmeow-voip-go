package dsp

import (
	"encoding/json"
	"math"
)

// DspOptions is the JSON contract for the one-shot buffer processor
// (wago_dsp_apply). All fields optional.
type DspOptions struct {
	GainDb    float64 `json:"gain_db"`
	Normalize *struct {
		PeakTarget float64 `json:"peak_target"` // linear peak target, e.g. 0.95
	} `json:"normalize"`
	AGC *struct {
		TargetRms float64 `json:"target_rms"`  // linear RMS target, e.g. 0.1 (-20 dBFS)
		MaxGainDb float64 `json:"max_gain_db"` // gain ceiling
		AttackMs  float64 `json:"attack_ms"`   // gain rise time
		ReleaseMs float64 `json:"release_ms"`  // gain fall time
	} `json:"agc"`
	SoftClip bool `json:"soft_clip"` // tanh knee above the limiter threshold
}

// AGC is a streaming automatic gain control with a per-sample one-pole
// envelope, per-sample gain smoothing and a soft limiter stage. One AGC
// per stream; not goroutine-safe.
type AGC struct {
	targetRms   float64
	maxGain     float64 // linear
	attackCoef  float64 // per-sample smoothing toward higher gain
	releaseCoef float64
	gain        float64 // current linear gain
	limiterTh   float64
	softClip    bool
	msCoef      float64 // one-pole mean-square window
	ms          float64 // running mean square
}

// NewAGC builds an AGC. targetRms is linear RMS (0.1 = -20 dBFS),
// maxGainDb clamps amplification, attack/release are milliseconds.
func NewAGC(targetRms, maxGainDb, attackMs, releaseMs float64, sampleRate int, softClip bool) *AGC {
	if targetRms <= 0 {
		targetRms = 0.1
	}
	if maxGainDb <= 0 {
		maxGainDb = 12
	}
	a := &AGC{
		targetRms: targetRms,
		maxGain:   math.Pow(10, maxGainDb/20),
		limiterTh: math.Pow(10, -1.0/20), // -1 dBFS ceiling
		softClip:  softClip,
		gain:      1,
		msCoef:    math.Exp(-1 / (0.1 * float64(sampleRate))), // ~100 ms RMS window
	}
	if attackMs > 0 {
		a.attackCoef = math.Exp(-1 / (attackMs / 1000 * float64(sampleRate)))
	} else {
		a.attackCoef = 0
	}
	if releaseMs > 0 {
		a.releaseCoef = math.Exp(-1 / (releaseMs / 1000 * float64(sampleRate)))
	} else {
		a.releaseCoef = 0
	}
	return a
}

// Process applies gain to a mono buffer and updates the internal state.
// Process applies gain to a mono buffer and updates the internal state.
// Envelope, target gain and gain smoothing all advance per sample, so
// the behavior is chunk-size independent.
func (a *AGC) Process(buf []float32) {
	for i := range buf {
		x := float64(buf[i])
		// one-pole mean-square envelope (~100 ms)
		a.ms = a.msCoef*a.ms + (1-a.msCoef)*x*x
		rms := math.Sqrt(a.ms)

		desired := 1.0
		if rms > 1e-9 {
			desired = a.targetRms / rms
		}
		if desired > a.maxGain {
			desired = a.maxGain
		}
		// Asymmetric smoothing: attack raises gain fast, release lowers
		// it slowly, so program loudness never pumps audibly.
		coef := a.releaseCoef
		if desired > a.gain {
			coef = a.attackCoef
		}
		a.gain = coef*a.gain + (1-coef)*desired

		buf[i] = a.limit(x * a.gain)
	}
}

// limit keeps samples under the ceiling, soft-clipping with a tanh knee.
func (a *AGC) limit(x float64) float32 {
	ax := math.Abs(x)
	th := a.limiterTh
	if ax <= th || ax == 0 {
		return float32(x)
	}
	over := ax - th
	head := 1 - th
	var mag float64
	if a.softClip {
		mag = th + head*math.Tanh(over/head)
	} else {
		mag = th // hard ceiling
	}
	if x < 0 {
		return float32(-mag)
	}
	return float32(mag)
}

// ApplyDsp runs the one-shot processing chain described by opts over an
// interleaved buffer in place and returns it.
func ApplyDsp(buf []float32, channels, sampleRate int, optsRaw []byte) ([]float32, error) {
	if len(buf) == 0 || channels <= 0 {
		return buf, nil
	}
	var opts DspOptions
	if len(optsRaw) > 0 {
		if err := json.Unmarshal(optsRaw, &opts); err != nil {
			return nil, err
		}
	}
	if opts.GainDb != 0 {
		g := math.Pow(10, opts.GainDb/20)
		for i := range buf {
			buf[i] = float32(float64(buf[i]) * g)
		}
	}
	if opts.Normalize != nil && opts.Normalize.PeakTarget > 0 {
		var peak float64
		for _, v := range buf {
			if a := math.Abs(float64(v)); a > peak {
				peak = a
			}
		}
		if peak > 1e-9 {
			g := opts.Normalize.PeakTarget / peak
			for i := range buf {
				buf[i] = float32(float64(buf[i]) * g)
			}
		}
	}
	if opts.AGC != nil {
		agc := NewAGC(
			opts.AGC.TargetRms,
			opts.AGC.MaxGainDb,
			opts.AGC.AttackMs,
			opts.AGC.ReleaseMs,
			sampleRate,
			opts.SoftClip,
		)
		frames := len(buf) / channels
		if channels == 1 {
			agc.Process(buf)
		} else {
			mono := DownmixStereo(buf)
			agc.Process(mono)
			// Apply the analyzed gain to both channels, keeping the image.
			_ = frames
			for i := 0; i < len(buf); i++ {
				buf[i] = agc.limit(float64(buf[i]) * agc.gain)
			}
		}
	} else if opts.SoftClip {
		agc := &AGC{limiterTh: math.Pow(10, -1.0/20), softClip: true}
		for i := range buf {
			buf[i] = agc.limit(float64(buf[i]))
		}
	}
	return buf, nil
}

// MeterResult carries loudness measurements of a buffer.
type MeterResult struct {
	RmsDb    float64 `json:"rms_db"`
	PeakDb   float64 `json:"peak_db"`
	Silent   bool    `json:"silent"`
	Samples  int     `json:"samples"`
	Channels int     `json:"channels"`
}

// Meter measures RMS and true peak in dBFS of an interleaved buffer.
func Meter(buf []float32, channels int, silenceFloor float64) MeterResult {
	if channels <= 0 {
		channels = 1
	}
	var sum float64
	peak := 0.0
	for _, v := range buf {
		x := float64(v)
		sum += x * x
		if a := math.Abs(x); a > peak {
			peak = a
		}
	}
	n := len(buf)
	if n == 0 {
		return MeterResult{RmsDb: -200, PeakDb: -200, Silent: true, Channels: channels}
	}
	rms := math.Sqrt(sum / float64(n))
	toDb := func(lin float64) float64 {
		if lin <= 1e-9 {
			return -200
		}
		return 20 * math.Log10(lin)
	}
	floor := silenceFloor
	if floor <= 0 {
		floor = 1e-4 // -80 dBFS
	}
	return MeterResult{
		RmsDb:    toDb(rms),
		PeakDb:   toDb(peak),
		Silent:   rms < floor,
		Samples:  n,
		Channels: channels,
	}
}
