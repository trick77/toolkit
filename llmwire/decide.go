package llmwire

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"unicode/utf8"
)

// Decisions: typed questions about one input, answered with probabilities
// instead of text. Non-streaming, one request per call, no sampling, no cap.
//
// Source: OpenAI's Decisions guide and API reference, read 2026-12-18. The
// reply is MEASURED on gpt-6-luna against api.openai.com the same day
// (TestProbe_Decide*, FINDINGS.md): the three answer shapes, names echoed,
// question order kept, score as the weighted mean of indexes from 0, cache
// lanes inside input_tokens. NOT measured: a refusal, the request limits.
// The second protocol is in systemone.go.
//
// An answer is a number a caller compares against a threshold, so the failure
// that matters is a missing one read as 0.0. Hence pointers on Answer, and a
// reply that does not answer exactly the questions asked is ErrResponseShape,
// never a partial result.

// routeDecisions is the decisions route, appended to the configured base URL.
const routeDecisions = "/decisions"

// QuestionKind is what a question asks for, and so what its answer holds.
type QuestionKind string

// The three kinds of question.
const (
	// QuestionPredicate asks how likely it is that a statement is true.
	QuestionPredicate QuestionKind = "predicate"
	// QuestionChoice asks for one of several options.
	QuestionChoice QuestionKind = "choice"
	// QuestionScore asks for a rating on ordered levels.
	QuestionScore QuestionKind = "score"
)

// Question is one question of a DecideRequest. Built by PredicateQuestion,
// ChoiceQuestion or ScoreQuestion only, so a predicate with options or a score
// without levels cannot be written. The zero Question is refused.
type Question struct {
	kind               QuestionKind
	name, instructions string
	options            []Option
	levels             []Level
}

// Option is one value a choice question may be answered with.
type Option struct {
	// Value is what comes back as Answer.Choice. Unique within its question.
	Value string
	// Description tells the model what the value stands for. Optional.
	Description string
}

// Level is one step of a score question's scale.
type Level struct {
	Label string
	// Description tells the model what the level stands for. Optional.
	Description string
}

// PredicateQuestion asks for the probability that the statement or question in
// instructions holds for the input. name ties the answer to the question and
// must be unique within the request.
func PredicateQuestion(name, instructions string) Question {
	return Question{kind: QuestionPredicate, name: name, instructions: instructions}
}

// ChoiceQuestion asks for one of options, at least two. See PredicateQuestion
// for name.
func ChoiceQuestion(name, instructions string, options ...Option) Question {
	return Question{kind: QuestionChoice, name: name, instructions: instructions, options: slices.Clone(options)}
}

// ScoreQuestion asks for a rating on levels, at least two, LOWEST FIRST. See
// PredicateQuestion for name.
func ScoreQuestion(name, instructions string, levels ...Level) Question {
	return Question{kind: QuestionScore, name: name, instructions: instructions, levels: slices.Clone(levels)}
}

// DecideRequest is one decisions request: every question is asked about the
// same input.
type DecideRequest struct {
	// Model is a registry id, matched exactly.
	Model     string
	Input     string
	Questions []Question
}

// Answer is the reply to one question. Which fields are set follows from Kind;
// the numbers are pointers, so one that was not given cannot be read as 0.
type Answer struct {
	// Name and Kind are the question's own.
	Name string
	Kind QuestionKind
	// Refused: the model declined this question. Everything below is unset;
	// the other answers of the same call stand.
	Refused bool

	// Probability that the statement is true, 0 to 1. Predicate only.
	Probability *float64

	// Choice is the Value of the option chosen. Choice only.
	Choice string
	// Options is the probability of every option asked, in the question's
	// order. Choice only.
	Options []OptionProbability

	// Score is the probability-weighted average of the level INDEXES, the
	// lowest level being 0, so it falls between levels: 1.1 on a three-level
	// scale. Score only.
	Score *float64
	// Levels is the probability of every level asked, in the question's order.
	// Score only.
	Levels []LevelProbability

	// Confidence is the model's own figure beside a choice or a score, nil
	// where none was reported. The vendor does not define how it is computed.
	Confidence *float64
}

// OptionProbability is how likely one option of a choice question is.
type OptionProbability struct {
	Value       string
	Probability float64
}

// LevelProbability is how likely one level of a score question is.
type LevelProbability struct {
	Label       string
	Probability float64
}

// DecideResponse is the answers, in the order of the questions.
type DecideResponse struct {
	Answers []Answer
	Usage   Usage
	Model   string
	Timing  Timing
	// Gateway is the proxy's headers, as on ChatResponse. Empty on a direct
	// route.
	Gateway Gateway
}

// decisionProtocol is one wire spelling of a decisions call, whole: its route,
// its body, its reply. parse returns one wireAnswer per answer sent, however
// the protocol keys them; checkAnswers holds them against the questions.
type decisionProtocol struct {
	route  string
	render func(*Profile, DecideRequest) ([]byte, error)
	parse  func(redactor, json.RawMessage, []Question) (decisionReply, error)
}

// decisionProtocols is keyed by the profile's wire_api, and is also what the
// loader accepts there.
var decisionProtocols = map[WireAPI]decisionProtocol{
	WireDecisions: {route: routeDecisions, render: renderDecisionsBody, parse: parseDecisionsReply},
	WireSystemOne: {route: routeSystemOne, render: renderSystemOneBody, parse: parseSystemOneReply},
}

// decisionReply is a decoded reply, its answers not yet checked.
type decisionReply struct {
	model   string
	usage   Usage
	answers []wireAnswer
}

// Decide asks every question about the input and returns one answer each.
//
// A reply that leaves a question out, adds one, or answers it as another kind
// is ErrResponseShape and no answers at all.
func (c *Client) Decide(ctx context.Context, req DecideRequest) (_ *DecideResponse, warnings []Warning, err error) {
	if c.routes != nil {
		return c.routedDecide(ctx, req)
	}
	p, err := c.planDecide(req)
	if err != nil {
		return nil, nil, err
	}
	wire := decisionProtocols[p.WireAPI]

	out := &DecideResponse{}
	sum := callSummary{kind: "decide", model: req.Model, questions: len(req.Questions)}
	defer func() {
		sum.timing, sum.gateway, sum.usage = out.Timing, out.Gateway, out.Usage
		sum.warnings, sum.err = warnings, err
		c.finish(sum)
	}()

	body, err := wire.render(p, req)
	if err != nil {
		return nil, nil, err
	}
	at := c.now()
	raw, hdr, timing, err := c.rawCall(ctx, http.MethodPost, wire.route, body)
	out.Timing = timing
	// Read before the error check, as on Chat: the call id is what matches a
	// failure to the gateway's own log.
	out.Gateway, warnings = parseGatewayHeaders(hdr)
	if err != nil {
		return nil, warnings, err
	}
	reply, err := wire.parse(c.redact, raw, req.Questions)
	if err != nil {
		return nil, warnings, err
	}

	// Priced before the answers are checked: a reply that answers the wrong
	// questions was billed like any other, and Stats has to say so.
	out.Model, out.Usage = reply.model, reply.usage
	cost, priceWarnings := priceCall(p, reply.usage, hdr, 200, at)
	out.Usage.Cost = cost
	split, splitWarnings := parseGatewayCost(hdr)
	out.Gateway.Cost = split
	warnings = slices.Concat(priceWarnings, warnings, splitWarnings)
	if cost.Provenance == Reported {
		warnings = append(warnings, adjustmentWarning(split)...)
	}

	if out.Answers, err = checkAnswers(req.Questions, reply.answers); err != nil {
		return nil, warnings, err
	}
	return out, warnings, nil
}

// planDecide resolves the model and refuses what the endpoint would. Nothing
// here is demotable: a decisions request has no optional knob to drop, so
// DecideRequest has no BestEffort.
func (c *Client) planDecide(req DecideRequest) (*Profile, error) {
	if err := c.checkServes(req.Model); err != nil {
		return nil, err
	}
	p, err := c.registry.Lookup(req.Model)
	if err != nil {
		return nil, err
	}
	if p.Endpoint != EndpointDecisions {
		return nil, &UnsupportedError{
			Model:   p.ID,
			Feature: "decisions",
			Reason:  fmt.Sprintf("this model serves %s and cannot take a decisions request", p.Endpoint),
		}
	}
	v := &validation{profile: p}
	v.checkDecide(req)
	if v.err != nil {
		return nil, v.err
	}
	return p, nil
}

// checkDecide holds a request against the profile's documented limits.
//
// Stricter than the reference in one way: it allows empty strings throughout
// (minLength 0), and an empty input, name, instruction, option or label is
// refused here. Each is an unfilled variable, and the model would answer it
// with a plausible probability.
func (v *validation) checkDecide(req DecideRequest) {
	d := v.profile.Decision
	tooLong := func(s string, limit int) bool { return limit > 0 && utf8.RuneCountInString(s) > limit }
	// encoding/json replaces broken bytes with U+FFFD: the model would read
	// another text, and an echoed name would not match after a billed call.
	const notUTF8 = "not valid UTF-8"
	switch {
	case req.Input == "":
		v.reject("input", "a decisions request needs an input to ask about")
	case !utf8.ValidString(req.Input):
		v.reject("input", "input is "+notUTF8)
	case tooLong(req.Input, d.MaxInputChars):
		v.reject("input", fmt.Sprintf("input is over the limit of %d characters", d.MaxInputChars))
	case len(req.Questions) == 0:
		v.reject("questions", "a decisions request needs at least one question")
	case d.MaxQuestions > 0 && len(req.Questions) > d.MaxQuestions:
		v.reject("questions", fmt.Sprintf("%d questions are over the limit of %d per request", len(req.Questions), d.MaxQuestions))
	}

	seen := make(map[string]bool, len(req.Questions))
	for i, q := range req.Questions {
		bad := func(format string, args ...any) {
			v.reject("questions", fmt.Sprintf("question %d: ", i)+fmt.Sprintf(format, args...))
		}
		switch {
		case q.kind == "":
			bad("is empty; build it with PredicateQuestion, ChoiceQuestion or ScoreQuestion")
		case q.name == "":
			bad("has no name, which is what ties its answer to it")
		case seen[q.name]:
			bad("repeats the name %q", q.name)
		case q.instructions == "":
			bad("has no instructions")
		case !utf8.ValidString(q.name) || !utf8.ValidString(q.instructions):
			bad("name or instructions are %s", notUTF8)
		case tooLong(q.name, d.MaxTextChars) || tooLong(q.instructions, d.MaxTextChars):
			bad("name or instructions are over the limit of %d characters", d.MaxTextChars)
		}
		seen[q.name] = true

		texts := make([][2]string, 0, len(q.options)+len(q.levels))
		noun, limit := "option", d.MaxOptions
		values := make(map[string]bool, len(q.options))
		for _, o := range q.options {
			if values[o.Value] {
				bad("lists the option %q twice", o.Value)
			}
			values[o.Value] = true
			texts = append(texts, [2]string{o.Value, o.Description})
		}
		if q.kind == QuestionScore {
			noun, limit = "level", d.MaxLevels
			for _, l := range q.levels {
				texts = append(texts, [2]string{l.Label, l.Description})
			}
		}
		if q.kind != QuestionPredicate {
			switch n := len(texts); {
			case n < 2:
				bad("has %d %ss; a %s needs at least 2", n, noun, q.kind)
			case limit > 0 && n > limit:
				bad("has %d %ss, over the limit of %d", n, noun, limit)
			}
		}
		for j, t := range texts {
			switch {
			case t[0] == "":
				bad("%s %d is empty", noun, j)
			case !utf8.ValidString(t[0]) || !utf8.ValidString(t[1]):
				bad("%s %d is %s", noun, j, notUTF8)
			case tooLong(t[0], d.MaxTextChars) || tooLong(t[1], d.MaxTextChars):
				bad("%s %d is over the limit of %d characters", noun, j, d.MaxTextChars)
			}
		}
		if v.err != nil {
			return
		}
	}
}

// renderDecisionsBody builds a POST /decisions body.
func renderDecisionsBody(p *Profile, req DecideRequest) ([]byte, error) {
	described := func(key, value, description string) map[string]any {
		m := map[string]any{key: value}
		if description != "" {
			m["description"] = description
		}
		return m
	}
	questions := make([]any, 0, len(req.Questions))
	for _, q := range req.Questions {
		w := map[string]any{"type": string(q.kind), "name": q.name, "instructions": q.instructions}
		switch q.kind {
		case QuestionPredicate:
		case QuestionChoice:
			choices := make([]any, 0, len(q.options))
			for _, o := range q.options {
				choices = append(choices, described("value", o.Value, o.Description))
			}
			w["choices"] = choices
		case QuestionScore:
			levels := make([]any, 0, len(q.levels))
			for _, l := range q.levels {
				levels = append(levels, described("label", l.Label, l.Description))
			}
			w["levels"] = levels
		}
		questions = append(questions, w)
	}
	return json.Marshal(map[string]any{"model": p.WireModelID, "input": req.Input, "questions": questions})
}

// answerRefusal is the type of an answer the model declined to give.
const answerRefusal = "refusal"

// wireAnswer is one answer of any type. Pointers throughout: absent has to be
// told from zero.
type wireAnswer struct {
	Type          string             `json:"type"`
	Name          *string            `json:"name"`
	Probability   *float64           `json:"probability"`
	Choice        *string            `json:"choice"`
	Score         *float64           `json:"score"`
	Confidence    *float64           `json:"confidence"`
	Probabilities []wireDistribution `json:"probabilities"`
}

// wireDistribution is one entry of an answer's distribution. Value is the
// option's string on a choice and the level's index, from 0, on a score.
type wireDistribution struct {
	Value       json.RawMessage `json:"value"`
	Label       *string         `json:"label"`
	Probability *float64        `json:"probability"`
}

// decodeDecisionReply reads what both protocols' replies share and returns the
// answers as they came.
func decodeDecisionReply(redact redactor, raw json.RawMessage) (decisionReply, json.RawMessage, error) {
	var w struct {
		Model   string          `json:"model"`
		Answers json.RawMessage `json:"answers"`
		Usage   json.RawMessage `json:"usage"`
		Error   json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return decisionReply{}, nil, fmt.Errorf("llmwire: %w: decoding decisions response: %w (body: %s)",
			ErrMalformedResponse, err, bodySnippet(redact, raw))
	}
	if jsonPresent(w.Error) {
		return decisionReply{}, nil, parseAPIErrorWith(redact, 0, raw)
	}
	return decisionReply{model: w.Model, usage: parseUsage(w.Usage)}, w.Answers, nil
}

// parseDecisionsReply decodes a POST /decisions reply. Its answers already
// come as a list in question order, so the questions are not needed.
func parseDecisionsReply(redact redactor, raw json.RawMessage, _ []Question) (decisionReply, error) {
	reply, answers, err := decodeDecisionReply(redact, raw)
	if err != nil {
		return decisionReply{}, err
	}
	// Entry by entry: one answer of an unexpected shape stays a blank entry,
	// which checkAnswers names by position, and the usage beside it is kept.
	var entries []json.RawMessage
	_ = json.Unmarshal(answers, &entries)
	reply.answers = make([]wireAnswer, len(entries))
	for i, e := range entries {
		if json.Unmarshal(e, &reply.answers[i]) != nil {
			reply.answers[i] = wireAnswer{}
		}
	}
	return reply, nil
}

// checkAnswers pairs the answers with the questions by position and holds each
// to what was asked. The names must agree too: the endpoint echoes a question's
// name and sends null only for an unnamed one, which checkDecide refuses.
//
// The errors give positions, never names, values or figures: they reach the
// log line.
func checkAnswers(qs []Question, got []wireAnswer) ([]Answer, error) {
	if len(got) != len(qs) {
		return nil, fmt.Errorf("llmwire: %w: asked %d questions and got %d answers", ErrResponseShape, len(qs), len(got))
	}
	out := make([]Answer, len(qs))
	for i, q := range qs {
		a, problem := q.read(got[i])
		if problem != "" {
			return nil, fmt.Errorf("llmwire: %w: answer %d %s", ErrResponseShape, i, problem)
		}
		out[i] = a
	}
	return out, nil
}

// read turns one wire answer into q's, or says what is wrong with it.
func (q Question) read(w wireAnswer) (a Answer, problem string) {
	a = Answer{Name: q.name, Kind: q.kind}
	switch {
	case w.Type == "":
		return a, "has no readable type"
	case w.Name == nil || *w.Name != q.name:
		return a, "does not carry its question's name"
	case w.Type == answerRefusal:
		a.Refused = true
		return a, ""
	case w.Type != string(q.kind):
		return a, fmt.Sprintf("is not the %s that was asked for", q.kind)
	}

	a.Confidence = w.Confidence
	switch q.kind {
	case QuestionPredicate:
		if w.Probability == nil {
			return a, "has no probability"
		}
		if !within(*w.Probability, 1) {
			return a, "gives a probability outside 0 to 1"
		}
		a.Probability = w.Probability
	case QuestionChoice:
		index := make(map[string]int, len(q.options))
		for i, o := range q.options {
			index[o.Value] = i
		}
		if w.Choice == nil {
			return a, "has no choice"
		}
		if _, ok := index[*w.Choice]; !ok {
			return a, "chose an option that was not offered"
		}
		ps, problem := distribution(len(q.options), w.Probabilities, func(d wireDistribution) (int, bool) {
			var v *string
			if json.Unmarshal(d.Value, &v) != nil || v == nil {
				return 0, false
			}
			i, ok := index[*v]
			return i, ok
		})
		if problem != "" {
			return a, problem
		}
		a.Choice = *w.Choice
		for i, o := range q.options {
			a.Options = append(a.Options, OptionProbability{Value: o.Value, Probability: ps[i]})
		}
	case QuestionScore:
		if w.Score == nil {
			return a, "has no score"
		}
		if !within(*w.Score, float64(len(q.levels)-1)) {
			return a, "gives a score outside its levels"
		}
		ps, problem := distribution(len(q.levels), w.Probabilities, func(d wireDistribution) (int, bool) {
			var v *int
			if json.Unmarshal(d.Value, &v) != nil || v == nil || *v < 0 || *v >= len(q.levels) {
				return 0, false
			}
			// The label is the cross-check that index 0 is the level this
			// side calls lowest.
			return *v, d.Label != nil && *d.Label == q.levels[*v].Label
		})
		if problem != "" {
			return a, problem
		}
		a.Score = w.Score
		for i, l := range q.levels {
			a.Levels = append(a.Levels, LevelProbability{Label: l.Label, Probability: ps[i]})
		}
	}
	return a, ""
}

// within reports whether v lies in [0, limit], rounding allowed for. Confidence
// is not held to a range: the vendor documents none.
func within(v, limit float64) bool {
	const epsilon = 1e-6
	return v >= -epsilon && v <= limit+epsilon
}

// distribution places each probability at the position its entry names: n
// entries, every position once, none without a figure. The entries' order is
// not documented, so it is not relied on.
func distribution(n int, entries []wireDistribution, position func(wireDistribution) (int, bool)) (ps []float64, problem string) {
	if len(entries) != n {
		return nil, fmt.Sprintf("gives %d probabilities for %d options", len(entries), n)
	}
	ps, seen := make([]float64, n), make([]bool, n)
	for _, e := range entries {
		i, ok := position(e)
		switch {
		case !ok:
			return nil, "gives a probability for an option that was not offered"
		case seen[i]:
			return nil, "gives two probabilities for one option"
		case e.Probability == nil:
			return nil, "lists an option without its probability"
		case !within(*e.Probability, 1):
			return nil, "gives a probability outside 0 to 1"
		}
		ps[i], seen[i] = *e.Probability, true
	}
	return ps, ""
}
