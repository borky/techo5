//go:build dot

// Package boards is a no-op stub on Dot builds, which have no screen.
package boards

type Feature struct{}

var shared = &Feature{}

func Get() *Feature { return shared }

// SetBoardVisible is a no-op on Dot builds.
func (f *Feature) SetBoardVisible(bool) {}

// BindWebAuth is a no-op on Dot builds.
func BindWebAuth(func() bool) {}

// BindWebActivity is a no-op on Dot builds.
func BindWebActivity(func()) {}
