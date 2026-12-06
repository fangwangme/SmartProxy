package app

import (
	"errors"
	"testing"
)

func TestValidationCommitSucceeded(t *testing.T) {
	cases := []struct {
		name       string
		successes  int
		failures   int
		successErr error
		failureErr error
		want       bool
	}{
		{"success committed", 1, 0, nil, nil, true},
		{"failure committed", 0, 1, nil, nil, true},
		{"success failed, failure empty", 1, 0, errors.New("write failed"), nil, false},
		{"failure failed, success empty", 0, 1, nil, errors.New("write failed"), false},
		{"both failed", 1, 1, errors.New("write failed"), errors.New("write failed"), false},
		{"nothing to write", 0, 0, nil, nil, false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := validationCommitSucceeded(test.successes, test.failures, test.successErr, test.failureErr); got != test.want {
				t.Fatalf("validationCommitSucceeded() = %v, want %v", got, test.want)
			}
		})
	}
}
