//go:build dot || panel

// Package ytcast is the YouTube cast receiver (feature.go): a Dot has no screen to cast to, and a
// Panel's player takes one address, where YouTube's picture and sound come apart.
package ytcast

// Here is whether this build has the receiver.
const Here = false
