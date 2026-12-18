package server

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/bezilla/switchyard/internal/accounts"
	"github.com/bezilla/switchyard/internal/provider"
)

// refusal is a request turned away before any provider was called. Both
// inference endpoints build the same one and differ only in how they write it.
type refusal struct {
	status int
	kind   string // the OpenAI error type
	code   string
	msg    string
}

// writeRefusal writes a refusal in the shape the endpoint's callers parse.
type writeRefusal func(http.ResponseWriter, refusal)

// nativeRefusal keeps /v1/chat's error shape, a string under "error", and adds
// the code so that a client does not have to match on prose.
func nativeRefusal(w http.ResponseWriter, r refusal) {
	writeJSON(w, r.status, map[string]string{"error": r.msg, "code": r.code})
}

// openAIRefusal writes the envelope OpenAI clients parse.
func openAIRefusal(w http.ResponseWriter, r refusal) {
	writeJSON(w, r.status, openAIErrorEnvelope{Error: openAIError{Message: r.msg, Type: r.kind, Code: r.code}})
}

// identify attributes a request, or refuses it and reports false.
//
// The Authorization header goes no further than this. provider.Request has no
// field that could carry it, and an upstream is sent its own credential from
// its own config.
func (s *Server) identify(w http.ResponseWriter, r *http.Request, write writeRefusal) (accounts.Caller, bool) {
	who, err := s.book.Identify(r.Header.Get("Authorization"))
	if err == nil {
		return who, true
	}
	s.tel.RecordAuthRejection(r.Context(), err)
	w.Header().Set("WWW-Authenticate", "Bearer")
	write(w, refusal{
		status: http.StatusUnauthorized, kind: "invalid_request_error", code: "invalid_api_key", msg: err.Error(),
	})
	return accounts.Caller{}, false
}

// admit checks a validated request against its caller's budgets, or refuses it
// and reports false. The caller must settle the returned hold.
func (s *Server) admit(w http.ResponseWriter, who accounts.Caller, req provider.Request, write writeRefusal) (*accounts.Hold, bool) {
	hold, err := s.book.Admit(who, s.router.WorstCaseCost(req))
	if err == nil {
		for _, b := range hold.Warnings {
			w.Header().Add("X-Switchyard-Budget-Warning", b.String())
		}
		return hold, true
	}

	// 429 with insufficient_quota is how the OpenAI API itself says "the money
	// is gone", so existing clients already know it apart from a rate limit.
	// 402 and 403 both read better and neither is what they look for.
	w.Header().Set("Retry-After", "1")
	var exceeded *accounts.ExceededError
	if errors.As(err, &exceeded) && !exceeded.Held {
		// The official clients retry every 429 by default. This one will not
		// succeed until the period turns over, and the header is how to say so.
		w.Header().Set("X-Should-Retry", "false")
		wait := math.Ceil(time.Until(exceeded.ResetsAt).Seconds())
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Max(wait, 1))))
	}
	write(w, refusal{
		status: http.StatusTooManyRequests, kind: "insufficient_quota", code: "insufficient_quota", msg: err.Error(),
	})
	return nil, false
}

// costUSD is a usage's cost as a response reports it: null when the model has no
// price, because 0 would tell the caller it was free.
func costUSD(u provider.Usage) any {
	if u.Unpriced {
		return nil
	}
	return u.CostUSD
}
