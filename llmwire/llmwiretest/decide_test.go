package llmwiretest_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/trick77/toolkit/llmwire"
	"github.com/trick77/toolkit/llmwire/llmwiretest"
)

func decideRequest() llmwire.DecideRequest {
	return llmwire.DecideRequest{Model: llmwiretest.DecideModel, Input: "text", Questions: []llmwire.Question{
		llmwire.PredicateQuestion("bug", "A defect?"),
		llmwire.ChoiceQuestion("team", "Which team?", llmwire.Option{Value: "web"}, llmwire.Option{Value: "billing"}, llmwire.Option{Value: "sales"}),
		llmwire.ScoreQuestion("severity", "How severe?", llmwire.Level{Label: "low"}, llmwire.Level{Label: "mid"}, llmwire.Level{Label: "high"}),
	}}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// Any valid question set is answered unscripted, priced at the synthetic rate.
func TestDecide_Unscripted(t *testing.T) {
	srv := llmwiretest.NewServer(t)
	resp, warnings, err := srv.Client().Decide(context.Background(), decideRequest())
	if err != nil || len(warnings) != 0 {
		t.Fatalf("Decide: %v, %v", err, warnings)
	}
	a := resp.Answers
	if *a[0].Probability != 1 || a[1].Choice != "web" || *a[2].Score != 0 {
		t.Errorf("answers %+v", a)
	}
	if resp.Usage.Cost.Provenance != llmwire.FromTable || resp.Usage.Cost.NanoUSD == 0 {
		t.Errorf("cost %+v", resp.Usage.Cost)
	}
	last := srv.Last()
	if last.Path != "/decisions" || last.Model() != llmwiretest.DecideModel || last.Body["input"] != "text" ||
		!slices.Equal(last.Questions(), []string{"bug", "team", "severity"}) {
		t.Errorf("recorded %+v", last)
	}
}

func TestDecide_Scripted(t *testing.T) {
	srv := llmwiretest.NewServer(t)
	c := srv.Client()
	srv.SetAnswer("bug", llmwiretest.Predicate(0.25))
	srv.SetAnswer("team", llmwiretest.Choose("billing", 0.6))
	srv.SetAnswer("severity", llmwiretest.Rate(0.1, 0.7, 0.2))
	resp, _, err := c.Decide(context.Background(), decideRequest())
	if err != nil {
		t.Fatal(err)
	}
	a := resp.Answers
	if *a[0].Probability != 0.25 {
		t.Errorf("predicate %+v", a[0])
	}
	if a[1].Choice != "billing" || !near(a[1].Options[1].Probability, 0.6) || !near(a[1].Options[0].Probability, 0.2) {
		t.Errorf("choice %+v", a[1])
	}
	if !near(*a[2].Score, 1.1) || a[2].Levels[1] != (llmwire.LevelProbability{Label: "mid", Probability: 0.7}) {
		t.Errorf("score %+v", a[2])
	}

	srv.SetAnswer("team", llmwiretest.Refuse())
	resp, _, err = c.Decide(context.Background(), decideRequest())
	if err != nil {
		t.Fatal(err)
	}
	if resp.Answers[0].Refused || !resp.Answers[1].Refused || resp.Answers[2].Refused {
		t.Errorf("answers %+v, want only the second refused", resp.Answers)
	}

	// A script that does not fit its question fails the call, never passes as
	// an answer.
	for _, tc := range []struct {
		name, question string
		answer         llmwiretest.Answer
	}{
		{"kind", "team", llmwiretest.Predicate(1)},
		{"option", "team", llmwiretest.Choose("legal", 1)},
		{"option probability", "team", llmwiretest.Choose("web", 1.5)},
		{"level count", "severity", llmwiretest.Rate(0.5, 0.2, 0.2, 0.1)},
		{"level probabilities", "severity", llmwiretest.Rate(0, 1.5, 0)}, // score 1.5 is within the levels
	} {
		srv := llmwiretest.NewServer(t)
		srv.SetAnswer(tc.question, tc.answer)
		if _, _, err := srv.Client().Decide(context.Background(), decideRequest()); !errors.Is(err, llmwire.ErrResponseShape) {
			t.Errorf("wrong %s: %v", tc.name, err)
		}
	}
}

func TestSetError(t *testing.T) {
	srv := llmwiretest.NewServer(t)
	c := srv.Client()
	srv.SetError(429, "rate_limit_exceeded")
	_, _, err := c.Decide(context.Background(), decideRequest())
	var apiErr *llmwire.APIError
	if !errors.Is(err, llmwire.ErrRateLimited) || !errors.As(err, &apiErr) || apiErr.Code != "rate_limit_exceeded" {
		t.Errorf("err = %v", err)
	}
	if _, _, err := c.Embed(context.Background(), llmwire.EmbedRequest{Model: llmwiretest.EmbedModel, Inputs: []string{"a"}}); !errors.Is(err, llmwire.ErrRateLimited) {
		t.Errorf("embed: %v", err)
	}
	srv.SetError(0, "")
	if _, _, err := c.Decide(context.Background(), decideRequest()); err != nil {
		t.Errorf("after the error ended: %v", err)
	}
}

func TestHold(t *testing.T) {
	srv := llmwiretest.NewServer(t)
	c := srv.Client()
	decide := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, _, err := c.Decide(ctx, decideRequest())
			done <- err
		}()
		return done
	}

	// Released: answered.
	arrived, release := srv.Hold()
	done := decide(context.Background())
	recv(t, arrived)
	if n := len(srv.Requests()); n != 1 {
		t.Errorf("%d requests recorded while held, want 1", n)
	}
	select {
	case err := <-done:
		t.Fatalf("a held call returned: %v", err)
	default:
	}
	release()
	release() // harmless twice
	if err := recv(t, done); err != nil {
		t.Errorf("released: %v", err)
	}

	// Cancelled: the caller's own error.
	arrived, _ = srv.Hold()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done = decide(ctx)
	recv(t, arrived)
	cancel()
	if err := recv(t, done); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

// A call nobody releases hangs neither an explicit Close nor the end of the
// test, and is answered.
func TestHold_CloseReleases(t *testing.T) {
	for name, explicit := range map[string]bool{"explicit Close": true, "end of the test": false} {
		done := make(chan error, 1)
		t.Run(name, func(t *testing.T) {
			srv := llmwiretest.NewServer(t)
			arrived, release := srv.Hold()
			go func() {
				_, _, err := srv.Client().Decide(context.Background(), decideRequest())
				done <- err
			}()
			recv(t, arrived)
			if !explicit {
				return
			}
			closed := make(chan struct{})
			go func() {
				defer close(closed)
				srv.Close()
				srv.Close() // harmless twice, and so is a late release
				release()
			}()
			recv(t, closed)
		})
		if err := recv(t, done); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// recv waits for ch, and no longer than a loaded machine could need.
func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatal("nothing arrived in 30 s")
		panic("unreachable")
	}
}
