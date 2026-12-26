package oww

import (
	"math"
	"math/rand/v2"
	"os"
	"testing"

	"github.com/HuskerMinion/techo5/echod/internal/lib/tflite"
)

func TestMelMatchesReferenceModel(t *testing.T) {
	raw, err := os.ReadFile("assets/melspectrogram.tflite")
	if err != nil {
		t.Fatal(err)
	}
	m, err := tflite.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := tflite.New(m)
	if err != nil {
		t.Fatal(err)
	}

	front := newMelFront()
	const n = melLookback + Step

	rng := rand.New(rand.NewPCG(7, 11))
	cases := []struct {
		name string
		pcm  []int16
	}{
		{"silence", make([]int16, n)},
		{"tones", func() []int16 {
			out := make([]int16, n)
			for i := range out {
				tm := float64(i) / SampleRate
				env := 0.4 + 0.6*math.Sin(2*math.Pi*3*tm)
				v := env * (6000*math.Sin(2*math.Pi*440*tm) + 2500*math.Sin(2*math.Pi*1750*tm))
				out[i] = int16(v)
			}
			return out
		}()},
		{"chirp", func() []int16 {
			out := make([]int16, n)
			for i := range out {
				f := float64(i) / SampleRate
				v := 3000*math.Sin(2*math.Pi*(200+300*f)*f) +
					1200*math.Sin(2*math.Pi*1100*f) +
					400*math.Sin(2*math.Pi*2700*f)
				out[i] = int16(v)
			}
			return out
		}()},
		{"noise", func() []int16 {
			out := make([]int16, n)
			for i := range out {
				out[i] = int16(rng.IntN(16001) - 8000)
			}
			return out
		}()},
		{"impulse", func() []int16 {
			out := make([]int16, n)
			out[n/2] = 32767
			return out
		}()},
		{"onset", func() []int16 {
			// Half silence followed by a loud tone, exercising the 80 dB cross-frame dynamic range clip.
			out := make([]int16, n)
			for i := n / 2; i < n; i++ {
				tm := float64(i) / SampleRate
				out[i] = int16(24000 * math.Sin(2*math.Pi*1000*tm))
			}
			return out
		}()},
	}

	var got []float32
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref.ResizeInput(0, []int{1, len(tc.pcm)})
			in := ref.Input(0)
			for i, s := range tc.pcm {
				in.F32[i] = float32(s)
			}
			if err := ref.Invoke(); err != nil {
				t.Fatal(err)
			}
			want := ref.Output(0).F32

			var err error
			got, err = front.compute(tc.pcm, got)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(want) {
				t.Fatalf("len(got)=%d want=%d", len(got), len(want))
			}
			if frames := len(got) / melBins; frames != embedStride {
				t.Fatalf("got %d frames per step, want %d", frames, embedStride)
			}

			var worst float64
			for i := range want {
				if d := math.Abs(float64(got[i] - want[i])); d > worst {
					worst = d
				}
			}
			t.Logf("%s: max abs diff = %.3e dB", tc.name, worst)
			if worst > 5e-3 {
				t.Errorf("%s: max abs diff %.3e dB exceeds 5e-3", tc.name, worst)
			}
		})
	}
}

func TestMelMatchesEmbeddings(t *testing.T) {
	raw, err := os.ReadFile("assets/melspectrogram.tflite")
	if err != nil {
		t.Fatal(err)
	}
	melParsed, err := tflite.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	refMel, err := tflite.New(melParsed)
	if err != nil {
		t.Fatal(err)
	}
	embParsed, err := tflite.Parse(embedModel)
	if err != nil {
		t.Fatal(err)
	}
	refEmb, err := tflite.NewStream(embParsed, []int{1, embedFrames, melBins, 1})
	if err != nil {
		t.Fatal(err)
	}

	const n = SampleRate * 2
	pcm := make([]int16, n)
	for i := range pcm {
		f := float64(i) / SampleRate
		v := 3000*math.Sin(2*math.Pi*(200+300*f)*f) +
			1200*math.Sin(2*math.Pi*1100*f) +
			400*math.Sin(2*math.Pi*2700*f)
		pcm[i] = int16(v)
	}

	e, err := New()
	if err != nil {
		t.Fatal(err)
	}
	e.maxFrames = 1 << 20
	if _, err := e.Process(pcm); err != nil {
		t.Fatal(err)
	}

	var refFeats []float32
	for off := 0; off+melLookback+Step <= len(pcm); off += Step {
		w := pcm[off : off+melLookback+Step]
		refMel.ResizeInput(0, []int{1, len(w)})
		in := refMel.Input(0)
		for i, s := range w {
			in.F32[i] = float32(s)
		}
		if err := refMel.Invoke(); err != nil {
			t.Fatal(err)
		}
		mels := make([]float32, len(refMel.Output(0).F32))
		for i, v := range refMel.Output(0).F32 {
			mels[i] = v*melScale + melOffset
		}
		emb, err := refEmb.Write(mels)
		if err != nil {
			t.Fatal(err)
		}
		refFeats = append(refFeats, emb...)
	}

	if len(e.feats) != len(refFeats) || len(e.feats) == 0 {
		t.Fatalf("embedding count = %d, want %d", len(e.feats), len(refFeats))
	}
	var worst float64
	for i := range refFeats {
		if d := math.Abs(float64(e.feats[i] - refFeats[i])); d > worst {
			worst = d
		}
	}
	t.Logf("embeddings (%d values): max abs diff = %.3e", len(refFeats), worst)
	if worst > 1e-3 {
		t.Errorf("embedding max abs diff %.3e exceeds 1e-3", worst)
	}
}

func TestEmbeddingModelShapes(t *testing.T) {
	m, err := tflite.Parse(embedModel)
	if err != nil {
		t.Fatal(err)
	}
	in, err := tflite.New(m)
	if err != nil {
		t.Fatal(err)
	}

	in.ResizeInput(0, []int{1, embedFrames, melBins, 1})
	for i := range in.Input(0).F32 {
		in.Input(0).F32[i] = 1
	}
	if err := in.Invoke(); err != nil {
		t.Fatal(err)
	}

	out := in.Output(0)
	t.Logf("embedding: shape %v out, %d values", out.Shape, out.Count())
	if out.Count() != embedDims {
		t.Errorf("got %d values, want %d", out.Count(), embedDims)
	}
	for i, v := range out.F32 {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			t.Fatalf("embedding value %d is %v", i, v)
		}
	}
}

// Silence must run the whole pipeline without producing a detection for a loaded model, which is
// also the cheapest check that every kernel the models need is wired up.
func TestProcessSilence(t *testing.T) {
	e, err := New()
	if err != nil {
		t.Fatal(err)
	}

	silence := make([]int16, Step)
	for range 20 {
		if _, err := e.Process(silence); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(e.feats) / embedDims; got == 0 {
		t.Error("no embeddings were produced")
	}
}
