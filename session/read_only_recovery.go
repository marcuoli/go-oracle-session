package session

import (
	"context"
	"errors"
	"net"
	"reflect"
	"regexp"
	"strings"
	"time"
)

var (
	// ErrReadOnlyRecoveryConfig identifies missing callbacks or invalid bounds.
	ErrReadOnlyRecoveryConfig = errors.New("invalid read-only recovery configuration")
	// ErrReadOnlyCandidate identifies an admission without an owned candidate.
	ErrReadOnlyCandidate = errors.New("read-only admission returned no disposable connection")
	// ErrReadOnlyIdentity identifies a connection without the required identity.
	ErrReadOnlyIdentity = errors.New("read-only connection identity did not match")
	// ErrReadOnlyAttempts identifies exhaustion of the physical admission budget.
	ErrReadOnlyAttempts = errors.New("read-only connection attempts exhausted")
)

// ReadOnlyIdentity reports the result of verifying identity on the acquired connection.
type ReadOnlyIdentity uint8

const (
	// ReadOnlyMatch admits the expected database, role, container, instance and startup.
	ReadOnlyMatch ReadOnlyIdentity = iota + 1
	// ReadOnlyRedirectedPeer identifies a positively verified different instance
	// in the same approved RAC service. All other required identity facts must match.
	ReadOnlyRedirectedPeer
	// ReadOnlyMismatch rejects an unverified or unexpected identity.
	ReadOnlyMismatch
)

// ReadOnlyCandidate owns a connection before it is admitted. Discard must retire
// the physical lease and join its cleanup rather than return it to a pool.
// A successful recovery transfers this candidate to the caller.
type ReadOnlyCandidate[T any] struct {
	Value   T
	Discard func() error
}

// ReadOnlyDial performs one contextual connection admission on one approved
// route. Only ConfirmReadOnlyListenerRefusal can authorize another route after
// a failed dial. The dial must finish disposal before returning a nil candidate.
// If it returns a candidate with an error, recovery discards it and stops.
type ReadOnlyDial[T any] func(context.Context) (*ReadOnlyCandidate[T], error)

// ReadOnlyRecovery defines the caller-owned routes and the verification required
// before read-only work. Service must use the original approved route. Selector is
// an optional initial route derived from it. AlternateService and AlternateListener
// must be independently approved for a service or listener refusal, respectively.
//
// Verify checks identity on the same physical connection and performs only the
// caller's read-only admission probes. Callbacks must honor cancellation and join
// their work before returning. MaxAttempts must be positive and includes the first
// admission. Backoff is a non-negative delay between attempts.
type ReadOnlyRecovery[T any] struct {
	Service           ReadOnlyDial[T]
	Selector          ReadOnlyDial[T]
	AlternateService  ReadOnlyDial[T]
	AlternateListener ReadOnlyDial[T]
	Verify            func(context.Context, T) (ReadOnlyIdentity, error)
	MaxAttempts       int
	Backoff           time.Duration
}

type readOnlyRoute uint8

const (
	readOnlyService readOnlyRoute = iota
	readOnlySelector
	readOnlyAlternateService
	readOnlyAlternateListener
	readOnlyNoRoute
)

// RecoverReadOnly admits a verified connection before the caller's read-only work.
// It retries only confirmed listener refusals with an approved route or a
// positively verified RAC redirect. A 12521 refusal or verified redirect from the selector
// moves to the original Service. The helper does not synthesize
// routes, authorize SQL, or replay work on an already admitted connection.
func RecoverReadOnly[T any](ctx context.Context, options ReadOnlyRecovery[T]) (*ReadOnlyCandidate[T], error) {
	if ctx == nil || options.Service == nil || options.Verify == nil || options.MaxAttempts < 1 || options.Backoff < 0 {
		return nil, ErrReadOnlyRecoveryConfig
	}
	dials := [...]ReadOnlyDial[T]{options.Service, options.Selector, options.AlternateService, options.AlternateListener}
	route := readOnlyService
	if options.Selector != nil {
		route = readOnlySelector
	}
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		candidate, err := dials[route](ctx)
		if canceled := ctx.Err(); canceled != nil {
			return nil, discardReadOnlyCandidate(candidate, errors.Join(canceled, err))
		}
		if err != nil {
			if candidate != nil {
				return nil, discardReadOnlyCandidate(candidate, err)
			}
			next := route.afterListenerRefusal(err)
			if next == readOnlyNoRoute || dials[next] == nil {
				return nil, err
			}
			route = next
		} else {
			if candidate == nil || candidate.Discard == nil {
				return nil, ErrReadOnlyCandidate
			}
			identity, verifyErr := verifyReadOnlyCandidate(ctx, candidate, options.Verify)
			if canceled := ctx.Err(); canceled != nil {
				return nil, discardReadOnlyCandidate(candidate, errors.Join(canceled, verifyErr))
			}
			if verifyErr != nil {
				return nil, discardReadOnlyCandidate(candidate, verifyErr)
			}
			switch identity {
			case ReadOnlyMatch:
				return candidate, nil
			case ReadOnlyRedirectedPeer:
				if cleanupErr := candidate.Discard(); cleanupErr != nil {
					return nil, errors.Join(ErrReadOnlyIdentity, cleanupErr)
				}
				if route == readOnlySelector {
					route = readOnlyService
				}
				err = ErrReadOnlyIdentity
			default:
				return nil, discardReadOnlyCandidate(candidate, ErrReadOnlyIdentity)
			}
		}
		if canceled := ctx.Err(); canceled != nil {
			return nil, errors.Join(canceled, err)
		}
		if attempt == options.MaxAttempts {
			return nil, errors.Join(ErrReadOnlyAttempts, err)
		}
		if waitErr := waitReadOnlyBackoff(ctx, options.Backoff); waitErr != nil {
			return nil, errors.Join(waitErr, err)
		}
	}
}

func verifyReadOnlyCandidate[T any](ctx context.Context, candidate *ReadOnlyCandidate[T], verify func(context.Context, T) (ReadOnlyIdentity, error)) (ReadOnlyIdentity, error) {
	returned := false
	defer func() {
		// The verifier can panic while recovery still owns the candidate.
		if !returned {
			_ = candidate.Discard()
		}
	}()
	identity, err := verify(ctx, candidate.Value)
	returned = true
	return identity, err
}

func discardReadOnlyCandidate[T any](candidate *ReadOnlyCandidate[T], cause error) error {
	if candidate == nil {
		return cause
	}
	if candidate.Discard == nil {
		return errors.Join(cause, ErrReadOnlyCandidate)
	}
	if err := candidate.Discard(); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

func waitReadOnlyBackoff(ctx context.Context, delay time.Duration) error {
	if delay == 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (route readOnlyRoute) afterListenerRefusal(err error) readOnlyRoute {
	// Alternate routes are terminal on refusal. They cannot form a fallback loop.
	refusal, confirmed := err.(readOnlyListenerRefusal)
	if confirmed && (route == readOnlyService || route == readOnlySelector) {
		switch refusal.code {
		case "12521":
			if route == readOnlySelector {
				return readOnlyService
			}
		case "12514":
			return readOnlyAlternateService
		case "12541":
			return readOnlyAlternateListener
		}
	}
	return readOnlyNoRoute
}

// ConfirmReadOnlyListenerRefusal marks a final dial failure as eligible for
// an approved route change. observedRefusal must be the original error from a
// positively observed pre-authentication listener refusal on that same dial.
// The caller must have joined admission and verified physical disposal before
// calling this function. Pass any disposal error as cleanupErr. Ordinary
// diagnostic, observer, or session errors alone are insufficient evidence.
// If evidence is incomplete, the original failure and any cleanup error are
// returned without authorizing a retry. Return the result directly from ReadOnlyDial.
func ConfirmReadOnlyListenerRefusal(failure, observedRefusal, cleanupErr error) error {
	if cleanupErr != nil {
		return errors.Join(failure, cleanupErr)
	}
	if observedRefusal == nil || !reflect.ValueOf(observedRefusal).Comparable() {
		return failure
	}
	leaf := readOnlyRefusalLeaf(failure)
	if leaf == nil || !reflect.ValueOf(leaf).Comparable() || leaf != observedRefusal {
		return failure
	}
	if code := readOnlyListenerCode(observedRefusal); code != "" {
		return readOnlyListenerRefusal{cause: failure, code: code}
	}
	return failure
}

type readOnlyListenerRefusal struct {
	cause error
	code  string
}

func (e readOnlyListenerRefusal) Error() string { return e.cause.Error() }
func (e readOnlyListenerRefusal) Unwrap() error { return e.cause }

var readOnlyJoinType = reflect.TypeOf(errors.Join(errors.New("cause")))

func readOnlyRefusalLeaf(err error) error {
	// Accept only the wrappers used by Open and the standard one-cause join.
	// A free-form context wrapper could conceal a failed observer or close.
	for depth := 0; err != nil && depth < 64; depth++ {
		value := reflect.ValueOf(err)
		if value.Kind() == reflect.Pointer && value.IsNil() {
			return nil
		}
		switch {
		case value.Type() == readOnlyJoinType:
			causes := err.(interface{ Unwrap() []error }).Unwrap()
			if len(causes) != 1 {
				return nil
			}
			err = causes[0]
		default:
			if operation, ok := err.(*Error); ok {
				if depth != 0 || operation.Operation != "connect" {
					return nil
				}
				err = operation.Unwrap()
				continue
			}
			switch err.(type) {
			case interface{ Unwrap() error }, interface{ Unwrap() []error }, *net.OpError, *net.DNSError:
				return nil
			}
			return err
		}
	}
	return nil
}

var readOnlyListenerToken = regexp.MustCompile("\\b(?:ORA|TNS)-[0-9]{5}\\b")

func readOnlyListenerCode(refusal error) string {
	message := refusal.Error()
	if len(message) > 16*1024 || strings.ContainsAny(message, "\r\n") {
		return ""
	}
	message = strings.TrimSpace(message)
	tokens := readOnlyListenerToken.FindAllString(message, 2)
	if len(tokens) != 1 || (message != tokens[0] && !strings.HasPrefix(message, tokens[0]+":")) {
		return ""
	}
	code := tokens[0][4:]
	switch code {
	case "12514", "12521", "12541":
		return code
	default:
		return ""
	}
}
