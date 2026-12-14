package stdbifrostfx_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/advdv/stdgo/fx/stdbifrostfx"
	"github.com/advdv/stdgo/fx/stdhttpclientfx"
	"github.com/advdv/stdgo/fx/stdzapfx"
	"github.com/advdv/stdgo/stdenvcfg"
	"github.com/cockroachdb/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"
)

// setup boots the module on a gateway that answers every request with
// status and body, and returns the client and the requests the gateway got.
func setup(tb testing.TB, status int, body string) (*stdbifrostfx.Client, *[]map[string]any) {
	tb.Helper()

	var got []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		got = append(got, req)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	tb.Cleanup(srv.Close)

	var client *stdbifrostfx.Client

	app := fxtest.New(tb,
		stdenvcfg.ProvideExplicitEnvironment(map[string]string{
			"STDBIFROST_URL":   srv.URL,
			"STDBIFROST_MODEL": "provider/model",
		}),
		stdzapfx.Fx(),
		stdzapfx.TestProvide(tb),
		stdhttpclientfx.Provide(),
		stdbifrostfx.Provide(),
		fx.Populate(&client),
	)
	app.RequireStart()
	tb.Cleanup(app.RequireStop)

	return client, &got
}

func TestFirstTokenNormalizesAndAddsUpCandidates(t *testing.T) {
	t.Parallel()

	// ln(0.5), ln(0.25), ln(0.125)
	client, got := setup(t, http.StatusOK, `{"choices":[{"logprobs":{"content":[{
		"token":"Yes","logprob":-0.6931471805599453,
		"top_logprobs":[
			{"token":"Yes","logprob":-0.6931471805599453},
			{"token":" yes","logprob":-1.3862943611198906},
			{"token":"No","logprob":-2.0794415416798357}]}]}}]}`)

	tokens, err := client.FirstToken(t.Context(), "Is it?")
	require.NoError(t, err)
	require.InDelta(t, 0.75, tokens["yes"], 1e-9)
	require.InDelta(t, 0.125, tokens["no"], 1e-9)
	require.Len(t, tokens, 2)

	require.Len(t, *got, 1)
	req := (*got)[0]
	require.Equal(t, "provider/model", req["model"])
	require.Equal(t, true, req["logprobs"])
	require.InDelta(t, stdbifrostfx.MaxCandidates, req["top_logprobs"], 0)
	require.InDelta(t, 1, req["max_tokens"], 0)
	require.Equal(t, "none", req["reasoning_effort"])
}

func TestFirstTokenWithoutTopLogprobsUsesTheToken(t *testing.T) {
	t.Parallel()

	client, _ := setup(t, http.StatusOK, `{"choices":[{"logprobs":{"content":[{"token":"No","logprob":0}]}}]}`)

	tokens, err := client.FirstToken(t.Context(), "Is it?")
	require.NoError(t, err)
	require.Equal(t, map[string]float64{"no": 1}, tokens)
}

func TestFirstTokenWithoutLogprobsFails(t *testing.T) {
	t.Parallel()

	client, _ := setup(t, http.StatusOK, `{"choices":[{"message":{"content":"yes"}}]}`)

	_, err := client.FirstToken(t.Context(), "Is it?")
	require.ErrorIs(t, err, stdbifrostfx.ErrNoLogprobs)
}

func TestFirstTokenIsRejectedOnClientErrorsButNotOnRateLimits(t *testing.T) {
	t.Parallel()

	for status, rejected := range map[int]bool{
		http.StatusUnprocessableEntity: true,
		http.StatusForbidden:           true,
		http.StatusTooManyRequests:     false,
		http.StatusBadGateway:          false,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()

			client, _ := setup(t, status, `{"error":{"message":"the prompt, quoted"}}`)

			_, err := client.FirstToken(t.Context(), "Is it?")
			require.Error(t, err)
			require.Equal(t, rejected, errors.Is(err, stdbifrostfx.ErrRejected), err)
			require.NotContains(t, err.Error(), "the prompt, quoted")
		})
	}
}

// rawBodies returns a client of a gateway that answers every request with
// status and body, and the bodies of the requests it got, byte for byte, as a
// recording replays them.
func rawBodies(tb testing.TB, status int, body string) (*stdbifrostfx.Client, *[]string) {
	tb.Helper()

	var got []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		got = append(got, string(data))

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	tb.Cleanup(srv.Close)

	return stdbifrostfx.New(stdbifrostfx.Config{
		URL: srv.URL, Model: "provider/model", Timeout: time.Minute,
	}, srv.Client()), &got
}

// TestFirstTokenRequestIsUnchanged pins the body FirstToken sends: services
// replay recordings of it, which match on it byte for byte.
func TestFirstTokenRequestIsUnchanged(t *testing.T) {
	t.Parallel()

	client, got := rawBodies(t, http.StatusOK, `{"choices":[{"logprobs":{"content":[{"token":"yes","logprob":0}]}}]}`)

	_, err := client.FirstToken(t.Context(), "Is it?")
	require.NoError(t, err)
	_, err = client.FirstToken(t.Context(), "Is this a certificate?",
		stdbifrostfx.Image{MediaType: "image/png", Data: []byte("\x89PNG")})
	require.NoError(t, err)

	require.Equal(t, []string{
		`{"model":"provider/model","messages":[{"role":"user","content":"Is it?"}],` +
			`"max_tokens":1,"temperature":0,"logprobs":true,"top_logprobs":20,"reasoning_effort":"none"}`,
		`{"model":"provider/model","messages":[{"role":"user","content":[` +
			`{"type":"text","text":"Is this a certificate?"},` +
			`{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw=="}}]}],` +
			`"max_tokens":1,"temperature":0,"logprobs":true,"top_logprobs":20,"reasoning_effort":"none"}`,
	}, *got)
}

func TestFirstTokenSendsImagesAfterThePrompt(t *testing.T) {
	t.Parallel()

	client, got := setup(t, http.StatusOK, `{"choices":[{"logprobs":{"content":[{"token":"yes","logprob":0}]}}]}`)

	_, err := client.FirstToken(t.Context(), "Is this a certificate?",
		stdbifrostfx.Image{MediaType: "image/png", Data: []byte("\x89PNG")})
	require.NoError(t, err)
	require.Len(t, *got, 1)
	require.Equal(t, []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "Is this a certificate?"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw=="}},
	}}}, (*got)[0]["messages"])
}

func TestCompleteReturnsTheTrimmedAnswer(t *testing.T) {
	t.Parallel()

	client, got := setup(t, http.StatusOK,
		`{"choices":[{"message":{"role":"assistant","content":"\n The certificate is not labelled ENG1. \n"}}]}`)

	answer, err := client.Complete(t.Context(), "Why?", 80, stdbifrostfx.ReasoningNone)
	require.NoError(t, err)
	require.Equal(t, "The certificate is not labelled ENG1.", answer)

	require.Len(t, *got, 1)
	req := (*got)[0]
	require.Equal(t, "provider/model", req["model"])
	require.InDelta(t, 80, req["max_tokens"], 0)
	require.Contains(t, req, "temperature")
	require.InDelta(t, 0, req["temperature"], 0)
	require.Equal(t, "none", req["reasoning_effort"])
	require.NotContains(t, req, "logprobs")
	require.NotContains(t, req, "top_logprobs")
	require.Equal(t, []any{map[string]any{"role": "user", "content": "Why?"}}, req["messages"])
}

func TestCompleteRequestBody(t *testing.T) {
	t.Parallel()

	client, got := rawBodies(t, http.StatusOK, `{"choices":[{"message":{"content":"Because."}}]}`)

	_, err := client.Complete(t.Context(), "Why?", 80, stdbifrostfx.ReasoningNone)
	require.NoError(t, err)
	require.Equal(t, []string{
		`{"model":"provider/model","messages":[{"role":"user","content":"Why?"}],` +
			`"max_tokens":80,"temperature":0,"reasoning_effort":"none"}`,
	}, *got)
}

func TestCompleteSendsImagesAfterThePrompt(t *testing.T) {
	t.Parallel()

	client, got := setup(t, http.StatusOK, `{"choices":[{"message":{"content":"It is a medical."}}]}`)

	_, err := client.Complete(t.Context(), "What is this?", 80, stdbifrostfx.ReasoningNone,
		stdbifrostfx.Image{MediaType: "image/png", Data: []byte("\x89PNG")},
		stdbifrostfx.Image{MediaType: "image/jpeg", Data: []byte("\xff\xd8")})
	require.NoError(t, err)
	require.Len(t, *got, 1)
	require.Equal(t, []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "What is this?"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw=="}},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/jpeg;base64,/9g="}},
	}}}, (*got)[0]["messages"])
}

func TestCompleteIsRejectedOnClientErrorsButNotOnRateLimits(t *testing.T) {
	t.Parallel()

	for status, rejected := range map[int]bool{
		http.StatusUnprocessableEntity: true,
		http.StatusForbidden:           true,
		http.StatusTooManyRequests:     false,
		http.StatusBadGateway:          false,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()

			client, _ := setup(t, status, `{"error":{"message":"the prompt, quoted"}}`)

			_, err := client.Complete(t.Context(), "the request's prompt", 80, stdbifrostfx.ReasoningNone)
			require.Error(t, err)
			require.Equal(t, rejected, errors.Is(err, stdbifrostfx.ErrRejected), err)
			require.NotContains(t, err.Error(), "the prompt, quoted")
			require.NotContains(t, err.Error(), "the request's prompt")
		})
	}
}

func TestCompleteWithoutAnAnswerFails(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"no choices":  `{"choices":[]}`,
		"no message":  `{"choices":[{"finish_reason":"stop"}]}`,
		"null text":   `{"choices":[{"message":{"content":null}}]}`,
		"empty text":  `{"choices":[{"message":{"content":""}}]}`,
		"only spaces": `{"choices":[{"message":{"content":" \n\t "}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client, _ := setup(t, http.StatusOK, body)

			_, err := client.Complete(t.Context(), "Why?", 80, stdbifrostfx.ReasoningNone)
			require.ErrorIs(t, err, stdbifrostfx.ErrNoAnswer)
		})
	}
}

func TestCompleteSendsTheReasoningEffort(t *testing.T) {
	t.Parallel()

	for effort, want := range map[string]string{
		stdbifrostfx.ReasoningNone:    `"max_tokens":80,"temperature":0,"reasoning_effort":"none"}`,
		stdbifrostfx.ReasoningHigh:    `"max_tokens":80,"temperature":0,"reasoning_effort":"high"}`,
		stdbifrostfx.ReasoningDefault: `"max_tokens":80,"temperature":0}`,
	} {
		t.Run(effort, func(t *testing.T) {
			t.Parallel()

			client, got := rawBodies(t, http.StatusOK, `{"choices":[{"message":{"content":"Because."}}]}`)

			_, err := client.Complete(t.Context(), "Why?", 80, effort)
			require.NoError(t, err)
			require.Equal(t, []string{
				`{"model":"provider/model","messages":[{"role":"user","content":"Why?"}],` + want,
			}, *got)
		})
	}
}
