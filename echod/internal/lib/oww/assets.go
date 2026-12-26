// Package oww runs openWakeWord models: a shared mel front end and speech embedding feeding a
// per-wake-word classifier.
package oww

import _ "embed"

// The speech embedding model is the same for every openWakeWord wake word, and every classifier is
// trained against this exact model, so it ships with the engine rather than alongside the models a
// user installs.
//
// Embedded on purpose, against the rule that big data (dictionaries, fonts, word lists, models) is
// downloaded on demand into the state folder rather than built into the daemon, as the person
// detection model is (feature/person). Hearing the wake word is the device's core job: it must work
// out of the box, offline, with nothing downloaded first. The mel spectrogram stage runs directly
// via lib/fft (mel.go), so melspectrogram.tflite stays on disk only as a test fixture.
//
//go:embed assets/embedding_model.tflite
var embedModel []byte
