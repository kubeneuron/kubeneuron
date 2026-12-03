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
	"reflect"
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

var (
	plainErrorType   = reflect.TypeOf(errors.New(""))
	wrapErrorType    = reflect.TypeOf(fmt.Errorf("%w", errors.New("")))
	wrapErrorsType   = reflect.TypeOf(fmt.Errorf("%w%w", errors.New(""), errors.New("")))
	joinedErrorsType = reflect.TypeOf(errors.Join(errors.New("")))
)

// Is reports whether err's text is KubeNeuron's own: err is Own, or it and
// every error it wraps are Wrappers or were made by errors.New, fmt.Errorf or
// errors.Join.
// A value a dependency formatted with %v or %s into such an error is not
// seen; the source scan in this package's tests keeps KubeNeuron's code
// from doing that.
func Is(err error) bool {
	if _, ok := err.(Own); ok {
		return true
	}
	if w, ok := err.(Wrapper); ok {
		return Is(w.Unwrap())
	}
	switch reflect.TypeOf(err) {
	case plainErrorType, wrapErrorType, wrapErrorsType, joinedErrorsType:
	default:
		return false
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			if !Is(inner) {
				return false
			}
		}
	case interface{ Unwrap() error }:
		return Is(e.Unwrap())
	}
	return true
}
