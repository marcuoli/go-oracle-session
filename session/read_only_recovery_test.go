package session_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/marcuoli/go-oracle-session/session"
)

func TestRecoverReadOnlyListenerRoutes(t *testing.T) {
	refusedSelector := errors.New("ORA-12521: instance is not registered")
	refusedService := errors.New("TNS-12514: service is not registered")
	refusedListener := errors.New("ORA-12541: no listener")
	auth := errors.New("ORA-01017: invalid credential")
	tests := []struct {
		name                 string
		refusal              error
		selector             bool
		alternative          string
		budget               int
		alternateDialFailure error
		want                 []string
		wantErr              error
	}{
		{"selector to original service", refusedSelector, true, "", 2, nil, []string{"selector", "service"}, nil},
		{"ordinary service never guesses a new route", refusedSelector, false, "listener", 2, nil, []string{"service"}, refusedSelector},
		{"explicit service alternate", refusedService, false, "service", 2, nil, []string{"service", "alternate service"}, nil},
		{"explicit listener alternate", refusedListener, true, "listener", 2, nil, []string{"selector", "alternate listener"}, nil},
		{"service refusal cannot select listener route", refusedService, false, "listener", 2, nil, []string{"service"}, refusedService},
		{"listener refusal cannot select service route", refusedListener, false, "service", 2, nil, []string{"service"}, refusedListener},
		{"only one initial attempt", refusedSelector, true, "", 1, nil, []string{"selector"}, session.ErrReadOnlyAttempts},
		{"alternate cannot start another fallback", refusedService, false, "both", 3, refusedListener, []string{"service", "alternate service"}, refusedListener},
		{"authentication is terminal", auth, true, "both", 3, nil, []string{"selector"}, auth},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			var disposed int
			dial := func(name string, refusal error) session.ReadOnlyDial[string] {
				return func(context.Context) (*session.ReadOnlyCandidate[string], error) {
					calls = append(calls, name)
					if refusal != nil {
						return nil, session.ConfirmReadOnlyListenerRefusal(errors.Join(refusal), refusal, nil)
					}
					return &session.ReadOnlyCandidate[string]{Value: name, Discard: func() error {
						disposed++
						return nil
					}}, nil
				}
			}
			serviceErr := tc.refusal
			if tc.selector {
				serviceErr = nil
			}
			options := session.ReadOnlyRecovery[string]{
				Service: dial("service", serviceErr), MaxAttempts: tc.budget,
				Verify: func(context.Context, string) (session.ReadOnlyIdentity, error) {
					return session.ReadOnlyMatch, nil
				},
			}
			if tc.selector {
				options.Selector = dial("selector", tc.refusal)
			}
			if tc.alternative == "service" || tc.alternative == "both" {
				options.AlternateService = dial("alternate service", tc.alternateDialFailure)
			}
			if tc.alternative == "listener" || tc.alternative == "both" {
				options.AlternateListener = dial("alternate listener", tc.alternateDialFailure)
			}
			got, err := session.RecoverReadOnly(t.Context(), options)
			if !slices.Equal(calls, tc.want) || !errors.Is(err, tc.wantErr) || disposed != 0 {
				t.Fatalf("calls=%v err=%v disposed=%d, want calls %v and err %v", calls, err, disposed, tc.want, tc.wantErr)
			}
			if tc.wantErr != nil {
				if got != nil {
					t.Fatal("failed recovery transferred ownership")
				}
				if tc.wantErr == session.ErrReadOnlyAttempts && !errors.Is(err, tc.refusal) {
					t.Fatalf("missing listener cause at budget exhaustion: %v", err)
				}
				return
			}
			if got == nil || got.Value != tc.want[len(tc.want)-1] {
				t.Fatalf("unexpected successful candidate: %#v", got)
			}
			if err := got.Discard(); err != nil || disposed != 1 {
				t.Fatalf("caller ownership was not transferred: %v, disposals=%d", err, disposed)
			}
		})
	}
}

type valueListenerError string

func (e valueListenerError) Error() string { return string(e) }

type zeroSizeListenerError struct{}

func (*zeroSizeListenerError) Error() string { return "ORA-12521: instance is not registered" }

type cyclicListenerError struct{}

func (e *cyclicListenerError) Error() string { return "ORA-12521: instance is not registered" }
func (e *cyclicListenerError) Unwrap() error { return e }

func TestRecoverReadOnlyRejectsMixedOrUnprovenRefusals(t *testing.T) {
	listener := errors.New("ORA-12521: instance is not registered")
	var typedNil *cyclicListenerError
	marked := session.ConfirmReadOnlyListenerRefusal(listener, listener, nil)
	cleanup := errors.New("disposal failed")
	unverified := errors.New(listener.Error())
	equalValue := valueListenerError(listener.Error())
	zeroSize := &zeroSizeListenerError{}
	type rejection struct {
		name    string
		failure error
	}
	noRetry := []rejection{
		{"raw listener-shaped error", listener},
		{"non-pointer witness", session.ConfirmReadOnlyListenerRefusal(equalValue, equalValue, nil)},
		{"zero-size pointer witness", session.ConfirmReadOnlyListenerRefusal(zeroSize, zeroSize, nil)},
		{"identical observer error text", session.ConfirmReadOnlyListenerRefusal(unverified, listener, nil)},
		{"wrapped untyped close failure", session.ConfirmReadOnlyListenerRefusal(fmt.Errorf("cleanup failed: %w", listener), listener, nil)},
		{"joined close failure", session.ConfirmReadOnlyListenerRefusal(errors.Join(listener, cleanup), listener, nil)},
		{"repeated underlying cause", session.ConfirmReadOnlyListenerRefusal(errors.Join(listener, listener), listener, nil)},
		{"terminal cleanup error", session.ConfirmReadOnlyListenerRefusal(listener, listener, cleanup)},
		{"marked refusal within compound failure", errors.Join(marked, cleanup)},
		{"additional deadline error", errors.Join(marked, context.DeadlineExceeded)},
		{"wrapped marked refusal", fmt.Errorf("observer failed: %w", marked)},
	}
	for _, message := range []string{
		"ORA-12521: instance is not registered\ncleanup failed",
		"ORA-12521: instance is not registered, ORA-01017: invalid credential",
		"ORA-12521: instance is not registered, ora-01017: invalid credential",
		"diagnostic mentions ORA-12521",
		"ORA-125210: different numeric code",
		"ORA-01017: invalid credential",
	} {
		cause := errors.New(message)
		noRetry = append(noRetry, rejection{message, session.ConfirmReadOnlyListenerRefusal(cause, cause, nil)})
	}
	for _, cause := range []error{
		&net.OpError{Op: "dial", Net: "tcp", Err: listener},
		&cyclicListenerError{},
		typedNil,
	} {
		noRetry = append(noRetry, rejection{fmt.Sprintf("%T", cause), session.ConfirmReadOnlyListenerRefusal(cause, cause, nil)})
	}
	for _, tc := range noRetry {
		t.Run(tc.name, func(t *testing.T) {
			failure := tc.failure
			got, err := session.RecoverReadOnly(t.Context(), session.ReadOnlyRecovery[int]{
				Selector: func(context.Context) (*session.ReadOnlyCandidate[int], error) {
					return nil, failure
				},
				Service: func(context.Context) (*session.ReadOnlyCandidate[int], error) {
					t.Fatal("unqualified error triggered a service dial")
					return nil, nil
				},
				Verify: func(context.Context, int) (session.ReadOnlyIdentity, error) {
					t.Fatal("no candidate was acquired")
					return 0, nil
				},
				MaxAttempts: 3,
			})
			if got != nil || err != failure {
				t.Fatal("the rejected refusal did not preserve its original cause")
			}
		})
	}
}

func TestRecoverReadOnlyRetiresVerifiedPeersBeforeRetry(t *testing.T) {
	var events []string
	dial := func(route string) session.ReadOnlyDial[string] {
		return func(context.Context) (*session.ReadOnlyCandidate[string], error) {
			events = append(events, "dial "+route)
			return &session.ReadOnlyCandidate[string]{Value: route, Discard: func() error {
				events = append(events, "retire "+route)
				return nil
			}}, nil
		}
	}
	var checks int
	got, err := session.RecoverReadOnly(t.Context(), session.ReadOnlyRecovery[string]{
		Selector: dial("selector"), Service: dial("service"), MaxAttempts: 3,
		Verify: func(_ context.Context, route string) (session.ReadOnlyIdentity, error) {
			events = append(events, "verify "+route)
			checks++
			if checks < 3 {
				return session.ReadOnlyRedirectedPeer, nil
			}
			return session.ReadOnlyMatch, nil
		},
	})
	want := []string{"dial selector", "verify selector", "retire selector", "dial service", "verify service", "retire service", "dial service", "verify service"}
	if err != nil || got == nil || got.Value != "service" || !slices.Equal(events, want) {
		t.Fatalf("candidate=%v err=%v events=%v, want %v", got, err, events, want)
	}
}

func TestRecoverReadOnlyStopsOnIdentityOrDisposalFailure(t *testing.T) {
	discardFailure := errors.New("retirement failed")
	verifyFailure := errors.New("identity unavailable")
	refusal := errors.New("ORA-12521: instance is not registered")
	tests := []struct {
		name                 string
		identity             session.ReadOnlyIdentity
		dialErr, verifyErr   error
		discardErr, expected error
	}{
		{"mismatched identity", session.ReadOnlyMismatch, nil, nil, nil, session.ErrReadOnlyIdentity},
		{"unknown identity", 0, nil, nil, nil, session.ErrReadOnlyIdentity},
		{"identity error", session.ReadOnlyRedirectedPeer, nil, verifyFailure, nil, verifyFailure},
		{"verified peer disposal failed", session.ReadOnlyRedirectedPeer, nil, nil, discardFailure, discardFailure},
		{"partial admission and refusal", 0, refusal, nil, discardFailure, refusal},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var retired int
			var verified int
			got, err := session.RecoverReadOnly(t.Context(), session.ReadOnlyRecovery[int]{
				Selector: func(context.Context) (*session.ReadOnlyCandidate[int], error) {
					return &session.ReadOnlyCandidate[int]{Discard: func() error {
						retired++
						return tc.discardErr
					}}, tc.dialErr
				},
				Service: func(context.Context) (*session.ReadOnlyCandidate[int], error) {
					t.Fatal("uncertain connection triggered a new admission")
					return nil, nil
				},
				Verify: func(context.Context, int) (session.ReadOnlyIdentity, error) {
					verified++
					return tc.identity, tc.verifyErr
				},
				MaxAttempts: 3,
			})
			if got != nil || !errors.Is(err, tc.expected) || retired != 1 || (tc.dialErr != nil && verified != 0) {
				t.Fatalf("candidate=%v err=%v retired=%d verified=%d", got, err, retired, verified)
			}
			if tc.discardErr != nil && !errors.Is(err, tc.discardErr) {
				t.Fatalf("discard cause was lost: %v", err)
			}
		})
	}
}

func TestRecoverReadOnlyDiscardsCandidateAfterVerifyPanic(t *testing.T) {
	panicValue := errors.New("verifier panicked")
	var discarded int
	defer func() {
		if got := recover(); got != panicValue || discarded != 1 {
			t.Fatalf("panic=%v discarded=%d", got, discarded)
		}
	}()
	_, _ = session.RecoverReadOnly(t.Context(), session.ReadOnlyRecovery[int]{
		Service: func(context.Context) (*session.ReadOnlyCandidate[int], error) {
			return &session.ReadOnlyCandidate[int]{Discard: func() error {
				discarded++
				return nil
			}}, nil
		},
		Verify: func(context.Context, int) (session.ReadOnlyIdentity, error) {
			panic(panicValue)
		},
		MaxAttempts: 2,
	})
}

func TestRecoverReadOnlyCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var calls int
		refusal := errors.New("ORA-12521: instance is not registered")
		go func() {
			time.Sleep(time.Second)
			cancel()
		}()
		started := time.Now()
		got, err := session.RecoverReadOnly(ctx, session.ReadOnlyRecovery[int]{
			Selector: func(context.Context) (*session.ReadOnlyCandidate[int], error) {
				calls++
				return nil, session.ConfirmReadOnlyListenerRefusal(errors.Join(refusal), refusal, nil)
			},
			Service: func(context.Context) (*session.ReadOnlyCandidate[int], error) {
				t.Fatal("cancellation during backoff triggered a new dial")
				return nil, nil
			},
			Verify: func(context.Context, int) (session.ReadOnlyIdentity, error) {
				t.Fatal("no candidate was acquired")
				return 0, nil
			},
			MaxAttempts: 3, Backoff: time.Minute,
		})
		if got != nil || !errors.Is(err, context.Canceled) || !errors.Is(err, refusal) || calls != 1 || time.Since(started) != time.Second {
			t.Fatalf("candidate=%v error=%v calls=%d elapsed=%v", got, err, calls, time.Since(started))
		}
	})
	for _, stage := range []string{"before dial", "during dial", "during verify"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if stage == "before dial" {
				cancel()
			}
			var retired, calls, verifications int
			got, err := session.RecoverReadOnly(ctx, session.ReadOnlyRecovery[int]{
				Service: func(context.Context) (*session.ReadOnlyCandidate[int], error) {
					calls++
					if stage == "during dial" {
						cancel()
					}
					return &session.ReadOnlyCandidate[int]{Discard: func() error {
						retired++
						return nil
					}}, nil
				},
				Verify: func(context.Context, int) (session.ReadOnlyIdentity, error) {
					verifications++
					cancel()
					return session.ReadOnlyMatch, nil
				},
				MaxAttempts: 3,
			})
			wantDial, wantVerify := 1, 0
			if stage == "before dial" {
				wantDial = 0
			}
			if stage == "during verify" {
				wantVerify = 1
			}
			if got != nil || !errors.Is(err, context.Canceled) || calls != wantDial || retired != wantDial || verifications != wantVerify {
				t.Fatalf("candidate=%v err=%v dials=%d discarded=%d verified=%d", got, err, calls, retired, verifications)
			}
		})
	}
}

func TestRecoverReadOnlyRequiresOwnedAdmissionAndBounds(t *testing.T) {
	options := session.ReadOnlyRecovery[int]{
		Service: func(context.Context) (*session.ReadOnlyCandidate[int], error) {
			t.Fatal("invalid bounds allowed a dial")
			return nil, nil
		},
		Verify: func(context.Context, int) (session.ReadOnlyIdentity, error) { return session.ReadOnlyMatch, nil },
	}
	if _, err := session.RecoverReadOnly(t.Context(), options); !errors.Is(err, session.ErrReadOnlyRecoveryConfig) {
		t.Fatalf("missing attempt limit: %v", err)
	}
	options.MaxAttempts = 2
	options.Service = func(context.Context) (*session.ReadOnlyCandidate[int], error) {
		return nil, nil
	}
	if _, err := session.RecoverReadOnly(t.Context(), options); !errors.Is(err, session.ErrReadOnlyCandidate) {
		t.Fatalf("missing owned candidate: %v", err)
	}
	options.Service = func(context.Context) (*session.ReadOnlyCandidate[int], error) {
		return &session.ReadOnlyCandidate[int]{}, nil
	}
	if _, err := session.RecoverReadOnly(t.Context(), options); !errors.Is(err, session.ErrReadOnlyCandidate) {
		t.Fatalf("missing physical discard callback: %v", err)
	}
}

func TestRecoverReadOnlyStopsAfterVerifiedPeerBudget(t *testing.T) {
	var attempts, discarded int
	got, err := session.RecoverReadOnly(t.Context(), session.ReadOnlyRecovery[int]{
		Service: func(context.Context) (*session.ReadOnlyCandidate[int], error) {
			attempts++
			return &session.ReadOnlyCandidate[int]{Discard: func() error {
				discarded++
				return nil
			}}, nil
		},
		Verify: func(context.Context, int) (session.ReadOnlyIdentity, error) {
			return session.ReadOnlyRedirectedPeer, nil
		},
		MaxAttempts: 3,
	})
	if got != nil || !errors.Is(err, session.ErrReadOnlyAttempts) || !errors.Is(err, session.ErrReadOnlyIdentity) || attempts != 3 || discarded != 3 {
		t.Fatalf("candidate=%v error=%v attempts=%d discarded=%d", got, err, attempts, discarded)
	}
}
