package llmwiretest

import (
	"encoding/json"
	"net/http"
	"sync"
)

// Answer is a scripted answer to one question of a Decide call, built by
// Predicate, Choose, Rate or Refuse. Scripting the wrong kind for a question,
// an option it does not offer, the wrong number of levels or a probability
// outside 0 to 1 makes the call fail with llmwire.ErrResponseShape, as a vendor's broken reply would.
type Answer struct {
	kind          string
	choice        string
	probabilities []float64
}

// Predicate answers a predicate question with its probability of being true.
func Predicate(probability float64) Answer {
	return Answer{kind: "predicate", probabilities: []float64{probability}}
}

// Choose answers a choice question with the option value at probability; the
// other options share the rest evenly.
func Choose(value string, probability float64) Answer {
	return Answer{kind: "choice", choice: value, probabilities: []float64{probability}}
}

// Rate answers a score question with one probability per level, lowest first.
// The score is their weighted average, as the vendor computes it.
func Rate(probabilities ...float64) Answer {
	return Answer{kind: "score", probabilities: append([]float64(nil), probabilities...)}
}

// Refuse declines a question of any kind; the others are still answered.
func Refuse() Answer { return Answer{kind: "refusal"} }

// SetAnswer scripts the answer later Decide calls get for the question of that
// name. A question without one is answered too: a predicate with 1, a choice
// with its first option, a score with its lowest level. So a mistyped name goes
// unnoticed and the default answers: assert on Request.Questions where it
// matters.
func (s *Server) SetAnswer(question string, a Answer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[question] = a
}

// SetError makes later calls on every route fail with this HTTP status and
// error code. Status 0 ends it.
func (s *Server) SetError(status int, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.code = status, code
}

// hold keeps requests waiting between arrival and reply.
type hold struct {
	arrived, released chan struct{}
	arrive, release   sync.Once
}

// Hold makes later calls on every route wait, recorded but unanswered, until
// release is called or the caller gives up. arrived is closed when the first
// one is waiting, so a test can cancel a call it knows is under way. Close, and
// with it the end of the test, releases too.
func (s *Server) Hold() (arrived <-chan struct{}, release func()) {
	h := &hold{arrived: make(chan struct{}), released: make(chan struct{})}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = append(s.held, h)
	return h.arrived, h.letGo
}

func (h *hold) letGo() { h.release.Do(func() { close(h.released) }) }

// wait blocks a request while a Hold is on, and reports false when its caller
// gave up.
func (h *hold) wait(r *http.Request) bool {
	select {
	case <-h.released:
		return true
	default:
	}
	h.arrive.Do(func() { close(h.arrived) })
	select {
	case <-h.released:
		return true
	case <-r.Context().Done():
		return false
	}
}

// Questions is the names of the questions a Decide call asked, in order.
func (r Request) Questions() []string {
	questions, _ := r.Body["questions"].([]any)
	names := make([]string, 0, len(questions))
	for _, raw := range questions {
		q, _ := raw.(map[string]any)
		name, _ := q["name"].(string)
		names = append(names, name)
	}
	return names
}

func decisions(w http.ResponseWriter, req Request, scripted map[string]Answer) {
	var body struct {
		Questions []question `json:"questions"`
	}
	raw, _ := json.Marshal(req.Body)
	_ = json.Unmarshal(raw, &body)
	answers := make([]any, len(body.Questions))
	for i, q := range body.Questions {
		a, ok := scripted[q.Name]
		if !ok {
			a = q.fallback()
		}
		answers[i] = q.answer(a)
	}
	writeJSON(w, map[string]any{"model": req.Model(), "answers": answers,
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 0, "total_tokens": 10}})
}

// question is one question as it arrives on the wire.
type question struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Choices []struct {
		Value string `json:"value"`
	} `json:"choices"`
	Levels []struct {
		Label string `json:"label"`
	} `json:"levels"`
}

// fallback is the answer to a question nobody scripted.
func (q question) fallback() Answer {
	switch {
	case q.Type == "choice" && len(q.Choices) > 0:
		return Choose(q.Choices[0].Value, 1)
	case q.Type == "score" && len(q.Levels) > 0:
		p := make([]float64, len(q.Levels))
		p[0] = 1
		return Rate(p...)
	}
	return Predicate(1)
}

// answer spells a on the wire as the answer to q.
func (q question) answer(a Answer) map[string]any {
	out := map[string]any{"type": a.kind, "name": q.Name}
	switch a.kind {
	case "predicate":
		out["probability"] = a.probabilities[0]
	case "choice":
		p, distribution := a.probabilities[0], make([]any, len(q.Choices))
		for i, c := range q.Choices {
			share := p
			if c.Value != a.choice {
				share = (1 - p) / float64(max(len(q.Choices)-1, 1))
			}
			distribution[i] = map[string]any{"value": c.Value, "probability": share}
		}
		out["choice"], out["confidence"], out["probabilities"] = a.choice, p, distribution
	case "score":
		var score, confidence float64
		distribution := make([]any, len(a.probabilities))
		for i, p := range a.probabilities {
			score += float64(i) * p
			confidence = max(confidence, p)
			level := map[string]any{"value": i, "probability": p}
			if i < len(q.Levels) {
				level["label"] = q.Levels[i].Label
			}
			distribution[i] = level
		}
		out["score"], out["confidence"], out["probabilities"] = score, confidence, distribution
	}
	return out
}
