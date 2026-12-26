package oww

import (
	"fmt"
	"math"

	"github.com/HuskerMinion/techo5/echod/internal/lib/fft"
)

const (
	melFFT    = 512
	melWinLen = 400
	melWinPad = (melFFT - melWinLen) / 2 // 56: centered 400-sample Hann window in 512-point FFT
	melHop    = 160
	melFMin   = 60.0
	melFMax   = 3800.0
	melFloor  = float32(1e-10)
	melTopDB  = float32(80)
	melLog10E = float32(0.43429446) // exact constant from melspectrogram.tflite (1 ULP below float32(1/ln(10)))
)

// melBand is one triangular mel filterbank row, stored only over its contiguous non-zero FFT bins.
type melBand struct {
	start int
	w     []float32
}

// melFront computes the same log-mel spectrogram as openWakeWord's melspectrogram.tflite (centered
// 400-sample periodic Hann window, 512-point STFT at hop 160, 32-band Slaney mel filterbank over
// 60–3800 Hz, 10*log10 power with 1e-10 floor and 80 dB dynamic range cap), using a real FFT
// instead of dense 257x512 convolutions.
type melFront struct {
	fft    *fft.Real
	win    [melWinLen]float32
	bands  [melBins]melBand
	minBin int
	maxBin int

	// Scratch buffers reused across steps so compute allocates nothing.
	buf   [melFFT]float32
	spec  [melFFT/2 + 1]complex64
	power [melFFT/2 + 1]float32
}

func newMelFront() *melFront {
	m := &melFront{
		fft:    fft.NewReal(melFFT),
		minBin: melFFT/2 + 1,
	}
	for j := range melWinLen {
		m.win[j] = float32(0.5 * (1 - math.Cos(2*math.Pi*float64(j)/float64(melWinLen))))
	}

	// 32-band Slaney-normalized triangular mel filterbank matching librosa / torch melspectrogram.
	const nBins = melFFT/2 + 1
	mMin, mMax := hzToMelSlaney(melFMin), hzToMelSlaney(melFMax)
	var pts [melBins + 2]float64
	for i := range pts {
		pts[i] = melToHzSlaney(mMin + (mMax-mMin)*float64(i)/float64(melBins+1))
	}
	for b := range melBins {
		fL, fC, fR := pts[b], pts[b+1], pts[b+2]
		enorm := 2.0 / (fR - fL)
		first, last := -1, -1
		var row [nBins]float32
		for k := range nBins {
			f := float64(k) * float64(SampleRate) / float64(melFFT)
			v := math.Max(0, math.Min((f-fL)/(fC-fL), (fR-f)/(fR-fC))) * enorm
			if v > 0 {
				if first == -1 {
					first = k
				}
				last = k
				row[k] = float32(v)
			}
		}
		w := make([]float32, last-first+1)
		copy(w, row[first:last+1])
		m.bands[b] = melBand{start: first, w: w}
		if first < m.minBin {
			m.minBin = first
		}
		if last > m.maxBin {
			m.maxBin = last
		}
	}
	return m
}

func hzToMelSlaney(f float64) float64 {
	const (
		fSp      = 200.0 / 3.0
		minLogHz = 1000.0
	)
	const minLogMel = minLogHz / fSp
	if f >= minLogHz {
		return minLogMel + math.Log(f/minLogHz)/(math.Log(6.4)/27.0)
	}
	return f / fSp
}

func melToHzSlaney(m float64) float64 {
	const (
		fSp      = 200.0 / 3.0
		minLogHz = 1000.0
	)
	const minLogMel = minLogHz / fSp
	if m >= minLogMel {
		return minLogHz * math.Exp((math.Log(6.4)/27.0)*(m-minLogMel))
	}
	return fSp * m
}

// compute writes the raw (unscaled) dB mel spectrogram frames for window into dst and returns it.
// window must contain at least melFFT samples; dst is grown as needed and reused across calls.
func (m *melFront) compute(window []int16, dst []float32) ([]float32, error) {
	if len(window) < melFFT {
		return nil, fmt.Errorf("oww: mel window %d shorter than %d", len(window), melFFT)
	}
	frames := (len(window)-melFFT)/melHop + 1
	need := frames * melBins
	if cap(dst) < need {
		dst = make([]float32, need)
	} else {
		dst = dst[:need]
	}

	// buf[0:melWinPad] and buf[melWinPad+melWinLen:] stay zero across frames.
	top := float32(math.Inf(-1))
	for f := range frames {
		src := window[f*melHop+melWinPad : f*melHop+melWinPad+melWinLen]
		dstBuf := m.buf[melWinPad : melWinPad+melWinLen]
		for j, s := range src {
			dstBuf[j] = float32(s) * m.win[j]
		}
		m.fft.Forward(m.buf[:], m.spec[:])

		for k := m.minBin; k <= m.maxBin; k++ {
			c := m.spec[k]
			re, im := real(c), imag(c)
			m.power[k] = re*re + im*im
		}

		out := dst[f*melBins : (f+1)*melBins]
		for b := range melBins {
			band := m.bands[b]
			p := m.power[band.start : band.start+len(band.w)]
			var sum float32
			for i, w := range band.w {
				sum += p[i] * w
			}
			if sum < melFloor {
				sum = melFloor
			}
			db := float32(math.Log(float64(sum))) * 10 * melLog10E
			out[b] = db
			if db > top {
				top = db
			}
		}
	}

	floor := top - melTopDB
	for i, v := range dst {
		if v < floor {
			dst[i] = floor
		}
	}
	return dst, nil
}
