package llmwire

import (
	"bytes"
	"encoding/json"
)

// The System One spelling of a decisions call: questions and answers are
// objects keyed by the question's name, options and levels are its criteria.
// Microsoft's decision models speak it, and LiteLLM serves it under /v1.
//
// Sources, read 2026-12-18, nothing here is MEASURED. Microsoft's how-to
// states the request, answers.<name>.noul and the score as the weighted mean
// of indexes from 0. The other reply fields are LiteLLM's /v1/systemone page;
// a published reply of microsoft-decision-1.1 to a choice agrees with it. No
// source shows that model's reply to a score.

// routeSystemOne is appended to the configured base URL: a gateway's /v1, or
// <resource>/providers/microsoft/v1.
const routeSystemOne = "/systemone"

// systemOnePredicate is what the protocol calls a predicate, as the question's
// type and as the field its probability is in.
const systemOnePredicate = "noul"

// member is one entry of a JSON object whose order counts.
type member struct {
	key   string
	value any
}

// orderedObject renders members in their given order, where a Go map would
// sort them: the model reads the options in the order they are sent.
func orderedObject(members []member) (json.RawMessage, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range members {
		if i > 0 {
			b.WriteByte(',')
		}
		key, err := json.Marshal(m.key)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(m.value)
		if err != nil {
			return nil, err
		}
		b.Write(key)
		b.WriteByte(':')
		b.Write(value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// systemOneLevel is a level as the protocol takes it: one text, with no field
// for a description.
func systemOneLevel(l Level) string {
	if l.Description == "" {
		return l.Label
	}
	return l.Label + ": " + l.Description
}

// renderSystemOneBody builds a POST /systemone body.
func renderSystemOneBody(p *Profile, req DecideRequest) ([]byte, error) {
	questions := make([]member, 0, len(req.Questions))
	for _, q := range req.Questions {
		w := map[string]any{"type": string(q.kind), "instructions": q.instructions}
		switch q.kind {
		case QuestionPredicate:
			w["type"] = systemOnePredicate
		case QuestionChoice:
			criteria := make([]member, 0, len(q.options))
			for _, o := range q.options {
				// The value again where there is no description: whether an
				// empty one is accepted is not documented.
				text := o.Description
				if text == "" {
					text = o.Value
				}
				criteria = append(criteria, member{o.Value, text})
			}
			object, err := orderedObject(criteria)
			if err != nil {
				return nil, err
			}
			w["criteria"] = object
		case QuestionScore:
			criteria := make([]string, 0, len(q.levels))
			for _, l := range q.levels {
				criteria = append(criteria, systemOneLevel(l))
			}
			w["criteria"] = criteria
		}
		questions = append(questions, member{q.name, w})
	}
	object, err := orderedObject(questions)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"model": p.WireModelID, "state": req.Input, "questions": object})
}

// systemOneAnswer is one answer of any type. Pointers: absent has to be told
// from zero.
type systemOneAnswer struct {
	Type       string   `json:"type"`
	Noul       *float64 `json:"noul"`
	Choice     *string  `json:"choice"`
	Score      *float64 `json:"score"`
	Confidence *float64 `json:"confidence"`
	// Probabilities is keyed by the option, or by the level's index.
	Probabilities map[string]*float64 `json:"probabilities"`
	// Legend names the level behind each index. Held against the question
	// for every index it gives a text for; Microsoft does not document it.
	Legend json.RawMessage `json:"legend"`
}

// parseSystemOneReply decodes a POST /systemone reply into one wireAnswer per
// question, in question order.
func parseSystemOneReply(redact redactor, raw json.RawMessage, qs []Question) (decisionReply, error) {
	reply, answers, err := decodeDecisionReply(redact, raw)
	if err != nil {
		return decisionReply{}, err
	}
	var byName map[string]json.RawMessage
	_ = json.Unmarshal(answers, &byName)
	reply.answers = make([]wireAnswer, 0, len(qs))
	for _, q := range qs {
		// Missing or of an unexpected shape: a blank entry, which checkAnswers
		// names by position.
		var a systemOneAnswer
		var w wireAnswer
		if json.Unmarshal(byName[q.name], &a) == nil {
			w = a.wire(q)
		}
		reply.answers = append(reply.answers, w)
		delete(byName, q.name)
	}
	// One entry too many per answer nobody asked for, which checkAnswers
	// refuses by count.
	for range byName {
		reply.answers = append(reply.answers, wireAnswer{})
	}
	return reply, nil
}

// wire is a as the answer to q. The name is the key it was found under.
func (a systemOneAnswer) wire(q Question) wireAnswer {
	w := wireAnswer{Type: a.Type, Name: &q.name, Probability: a.Noul, Choice: a.Choice, Score: a.Score, Confidence: a.Confidence}
	if a.Type == systemOnePredicate {
		w.Type = string(QuestionPredicate)
	}
	var legend map[string]json.RawMessage
	_ = json.Unmarshal(a.Legend, &legend)
	for key, p := range a.Probabilities {
		d := wireDistribution{Probability: p}
		if q.kind == QuestionScore {
			d.Value = json.RawMessage(key)
			var i int
			if json.Unmarshal(d.Value, &i) == nil && i >= 0 && i < len(q.levels) {
				var text *string
				if json.Unmarshal(legend[key], &text) != nil || text == nil || *text == systemOneLevel(q.levels[i]) {
					d.Label = &q.levels[i].Label
				}
			}
		} else {
			d.Value, _ = json.Marshal(key)
		}
		w.Probabilities = append(w.Probabilities, d)
	}
	return w
}
