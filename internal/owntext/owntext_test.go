// SPDX-License-Identifier: Apache-2.0

package owntext

import (
	"errors"
	"fmt"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func TestOnlyMarkedMessagesAreOwn(t *testing.T) {
	const marker = "test dependency detail"
	known := New("a validation failed")
	unknown := errors.New(marker)
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"cloud sentinel by identity":               {cloud.ErrAddFirstUnavailable, true},
		"copy of a cloud sentinel":                 {errors.New(cloud.ErrAddFirstUnavailable.Error()), false},
		"unknown context on a cloud sentinel":      {fmt.Errorf("%s: %w", marker, cloud.ErrAddFirstUnavailable), false},
		"plain dependency":                         {unknown, false},
		"identical unmarked text":                  {errors.New(known.Error()), false},
		"unmarked prefix with known cause":         {fmt.Errorf("%s: %w", marker, known), false},
		"join with unknown message":                {errors.Join(known, unknown), false},
		"marked message":                           {known, true},
		"marked wrapper around marked cause":       {Errorf("request: %w", known), true},
		"marked format with unknown cause":         {Errorf("request: %w", unknown), false},
		"marked format with unknown wrapped cause": {Errorf("%w: %w", known, unknown), false},
		"unknown error interpolated":               {Errorf("request: %s", unknown), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Is(tc.err); got != tc.want {
				t.Fatalf("Is(%q) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
	if !errors.Is(Errorf("validation: %w", known), known) || !errors.Is(Errorf("dependency: %w", unknown), unknown) {
		t.Fatal("wrapping lost the cause")
	}
}
