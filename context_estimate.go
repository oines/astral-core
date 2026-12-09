package astral

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"slices"
)

type contextUsageAnchor struct {
	index      int
	usage      Usage
	generation GenerationRecord
}

func cloneContext(view Context) Context {
	view.Request = cloneRequest(view.Request)
	view.Selection = clone(view.Selection)
	view.Sources = slices.Clone(view.Sources)
	view.facts = nil
	return view
}

// The usage fingerprint describes model-visible input. Decoding controls and
// the output reservation configure generation after that input.
func usageDigestRequest(request Request) Request {
	request.MaxOutputTokens = 0
	request.Options.Reasoning = ReasoningOptions{}
	request.Options.Temperature, request.Options.TopP = nil, nil
	request.Options.Stop, request.Options.Seed = nil, nil
	request.Options.FrequencyPenalty, request.Options.PresencePenalty = nil, nil
	return request
}

func contextDigest(request Request) string {
	return contextDigestReply(request, nil)
}

// Match the existing typed Request JSON exactly, while encoding one message at
// a time. The history body is never copied into an aggregate JSON buffer.
func contextDigestReply(request Request, reply *Message) string {
	request = usageDigestRequest(request)
	hash := sha256.New()
	if err := writeTypedRequest(hash, request, reply); err != nil {
		return ""
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (facts *requestFacts) contextDigestReply(request Request, reply Message) (string, bool) {
	if facts == nil || len(facts.contextPrefix) == 0 || !facts.matches(request) {
		return "", false
	}
	return finishContextDigest(facts.contextPrefix, facts.contextSuffix, &reply, len(request.Messages) > 0)
}

func finishContextDigest(prefix, suffix []byte, reply *Message, comma bool) (string, bool) {
	hash := sha256.New()
	if err := hash.(encoding.BinaryUnmarshaler).UnmarshalBinary(prefix); err != nil {
		return "", false
	}
	w := requestDigestWriter{out: bufio.NewWriter(hash)}
	if reply != nil {
		if comma {
			w.literal(",")
		}
		w.typedMessage(*reply)
	}
	w.literal("]")
	w.bytes(suffix)
	if w.err != nil || w.out.Flush() != nil {
		return "", false
	}
	return hex.EncodeToString(hash.Sum(nil)), true
}

func (facts *requestFacts) matches(request Request) bool {
	source := facts.source
	if (source.Messages == nil) != (request.Messages == nil) {
		return false
	}
	// MaxOutputTokens is deliberately absent: provenance always hashes zero.
	return source.ModelID == request.ModelID && source.ModelRevision == request.ModelRevision &&
		source.SystemPrompt == request.SystemPrompt && sameJSON(source.Tools, request.Tools) &&
		sameJSON(source.Options, request.Options) && sameRequestMessages(source.Messages, request.Messages)
}

// reportedContextTokens validates the exact ordinary request prefix covered by
// a usage anchor. Callers must prepare that request before checking its digest.
func reportedContextTokens(view Context, spec ModelSpec) (int, bool, error) {
	a := view.anchor
	if !hasReportedContextUsage(view, spec) {
		return 0, false, nil
	}
	digest := ""
	if facts := view.facts; facts != nil && facts.usageIndex == a.index && facts.matches(view.Request) {
		digest = facts.usageDigest
	}
	if digest == "" {
		covered := view.Request
		covered.Messages = covered.Messages[:a.index+1]
		digest = contextDigest(covered)
	}
	if digest != a.generation.ContextDigest {
		return 0, false, nil
	}
	total := a.usage.InputTokens
	if total > int(^uint(0)>>1)-a.usage.OutputTokens {
		return 0, false, fmtInvalid("reported usage overflows context estimate")
	}
	total += a.usage.OutputTokens
	return total, true, nil
}

func hasReportedContextUsage(view Context, spec ModelSpec) bool {
	a := view.anchor
	if a == nil || !a.usage.Available || a.usage.InputMissing || a.usage.OutputMissing ||
		a.index < 0 || a.index >= len(view.Request.Messages) || a.generation.ContextDigest == "" ||
		a.generation.Model != spec || a.usage.InputTokens < 0 || a.usage.OutputTokens < 0 ||
		(a.usage.InputTokens == 0 && a.usage.OutputTokens == 0) {
		return false
	}
	return true
}

// remapContextUsageAnchor aligns an existing usage anchor after projectRequest
// modifies or omits messages (for example stripping incompatible native data
// from another model or replacing unsupported images). reportedContextTokens
// still verifies the exact model spec and projected prefix digest afterward.
func remapContextUsageAnchor(anchor *contextUsageAnchor, before, after []Message, selection []int) *contextUsageAnchor {
	if anchor == nil || anchor.index < 0 || anchor.index >= len(before) {
		return nil
	}
	mapped := -1
	if len(before) == len(after) && anchor.index < len(selection) && selection[anchor.index] == anchor.index {
		mapped = anchor.index
	} else {
		for i := len(selection) - 1; i >= 0; i-- {
			if selection[i] == anchor.index {
				mapped = i
				break
			}
		}
		if mapped < 0 {
			if at := len(after) - (len(before) - anchor.index); at >= 0 && at < len(after) && sameRequestMessage(before[anchor.index], after[at]) {
				mapped = at
			}
		}
	}
	if mapped < 0 || mapped >= len(after) {
		return nil
	}
	remapped := *anchor
	remapped.index = mapped
	return &remapped
}

// estimateContext uses only the bounded active projection. Provenance survives
// reopen/fork on its assistant entry; no scan through archived attempts is needed.
func (s *Session) estimateContext(ctx context.Context, model Model, view Context) (int, error) {
	total, valid, err := reportedContextTokens(view, model.Spec())
	if err != nil {
		return 0, err
	}
	if !valid {
		return estimate(ctx, model, view.Request)
	}
	a := view.anchor
	if a.index+1 == len(view.Request.Messages) {
		return total, nil
	}
	// Subtract the empty request's fixed overhead. System/tools/options are
	// already covered by the provider's input count and must not be added twice.
	tail := Request{ModelID: view.Request.ModelID, ModelRevision: view.Request.ModelRevision, MaxOutputTokens: view.Request.MaxOutputTokens}
	base, err := estimate(ctx, model, tail)
	if err != nil {
		return 0, err
	}
	tail.Messages = view.Request.Messages[a.index+1:]
	count, err := estimate(ctx, model, tail)
	if err != nil {
		return 0, err
	}
	count = max(0, count-base)
	if total > int(^uint(0)>>1)-count {
		return 0, fmtInvalid("incremental context estimate overflow")
	}
	return total + count, nil
}

// estimateCompaction keeps reported usage for an unchanged selected prefix and
// estimates everything after it, including passive observations and the summary
// instruction. The new summary envelope is counted in full; the old envelope
// remains in reported usage, so no estimated subtraction can undercount history.
func estimateCompaction(ctx context.Context, model Model, source Context, request Request) (int, error) {
	total, valid, err := reportedContextTokens(source, model.Spec())
	if err != nil {
		return 0, err
	}
	if !valid || request.ModelID != source.Request.ModelID || request.ModelRevision != source.Request.ModelRevision {
		return estimate(ctx, model, request)
	}
	covered := source.anchor.index + 1
	if len(request.Messages) < covered || !sameRequestMessages(request.Messages[:covered], source.Request.Messages[:covered]) {
		return estimate(ctx, model, request)
	}
	tail := request
	tail.Messages = tail.Messages[covered:]
	count, err := estimate(ctx, model, tail)
	if err != nil {
		return 0, err
	}
	if total > int(^uint(0)>>1)-count {
		return 0, fmtInvalid("incremental compaction estimate overflow")
	}
	return total + count, nil
}
