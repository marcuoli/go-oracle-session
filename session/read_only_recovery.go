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
// route. It must report the listener refusal from admission itself and finish
// cleanup of a failed dial before returning a nil candidate.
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
// It retries only clean listener refusals with an approved route or a positively
// verified RAC redirect. A 12521 refusal or verified redirect from the selector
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
			identity, verifyErr := options.Verify(ctx, candidate.Value)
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
	if route == readOnlyService || route == readOnlySelector {
		switch cleanReadOnlyListenerCode(err) {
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

var readOnlyListenerToken = regexp.MustCompile("\\b(?:ORA|TNS)-[0-9]{5}\\b")

func cleanReadOnlyListenerCode(err error) string {
	var chain []error
	for err != nil && len(chain) < 64 {
		value := reflect.ValueOf(err)
		if value.Kind() == reflect.Pointer && value.IsNil() {
			return ""
		}
		switch err.(type) {
		case *net.OpError, *net.DNSError:
			return ""
		}
		chain = append(chain, err)
		if multi, ok := err.(interface{ Unwrap() []error }); ok {
			children := multi.Unwrap()
			// A single-child join carries only one cause. Multiple children may
			// conceal a failed close or authentication behind a listener code.
			if len(children) != 1 {
				return ""
			}
			err = children[0]
			continue
		}
		next := errors.Unwrap(err)
		if next == nil {
			return readOnlyListenerCodeFromChain(chain)
		}
		err = next
	}
	return ""
}

func readOnlyListenerCodeFromChain(chain []error) string {
	const maxMessageBytes = 16 * 1024
	leaf := chain[len(chain)-1].Error()
	if len(leaf) > maxMessageBytes || strings.ContainsAny(leaf, "\r\n") {
		return ""
	}
	leaf = strings.TrimSpace(leaf)
	tokens := readOnlyListenerToken.FindAllString(leaf, 2)
	if len(tokens) != 1 || (leaf != tokens[0] && !strings.HasPrefix(leaf, tokens[0]+":")) {
		return ""
	}
	code := tokens[0][4:]
	for _, wrapper := range chain[:len(chain)-1] {
		message := wrapper.Error()
		if len(message) > maxMessageBytes || strings.ContainsAny(message, "\r\n") {
			return ""
		}
		for _, token := range readOnlyListenerToken.FindAllString(message, -1) {
			if token[4:] != code {
				return ""
			}
		}
	}
	return code
}
