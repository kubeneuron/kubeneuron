// SPDX-License-Identifier: Apache-2.0

// Package owntext tells an error whose text KubeNeuron wrote from one that
// may carry a dependency's: a Kubernetes API, a store, a cloud SDK or an
// agent. A dependency's text can name a host, a database, an account, a
// role or a resource path, so it goes to the controller log, not to a
// reader.
package owntext

import (
	"errors"
	"fmt"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// Own is an error whose Error() is KubeNeuron's own sentence, whatever it
// wraps: the wrapped error is for errors.Is and errors.As and the log, not
// for its text.
type Own interface {
	error
	KubeNeuronText()
}

// Wrapper is an error whose Error() is KubeNeuron's own words around the
// error it wraps, or that error's text alone: its text is KubeNeuron's own
// when the wrapped error's is.
type Wrapper interface {
	error
	Unwrap() error
	KubeNeuronWrapper()
}

type message struct{ error }

func (message) KubeNeuronText() {}
func (m message) Unwrap() error { return m.error }

// New creates an error with an application-authored message for readers.
func New(text string) error { return message{errors.New(text)} }

// Errorf formats application-authored text with public fields. Error arguments
// keep their provenance, including when used with %w for errors.Is/As.
func Errorf(format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	for _, arg := range args {
		if cause, ok := arg.(error); ok && !Is(cause) {
			return err
		}
	}
	return message{err}
}

// Is reports whether the author explicitly marked the displayed text.
// An unmarked outer error can add its own text even around a known sentinel.
func Is(err error) bool {
	switch e := err.(type) {
	case Own:
		return true
	case Wrapper:
		return Is(e.Unwrap())
	default:
		// The separately versioned cloud module exposes this constant message
		// as a sentinel. Compare by identity so a wrapper cannot add text.
		return err == cloud.ErrAddFirstUnavailable
	}
}
