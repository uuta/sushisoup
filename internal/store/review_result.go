package store

import (
	"math"
	"math/big"
	"strings"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func reviewArray(value any) []any { values, _ := value.([]any); return values }

type ReviewPublication struct {
	ExecutionID  string
	ResultSHA256 *string
	// Document and Request are validated reviewprotocol documents.
	Document, Request *pyjson.Object
	Decisions         map[string]ReviewLensDecision
	Metrics           ReviewMetrics
	Candidates        []ReviewCandidate
}

type ReviewLensDecision struct {
	Launched bool
	Reason   string
}

type ReviewMetrics struct {
	InputBytes                                                             map[string]int64
	ReviewedDiffBytes, TotalInputBytes                                     int64
	CallCount, FloorCalls, OptionalCalls, ManagerCalls                     int64
	QueueWait, FloorRuntime, OptionalRuntime, ManagerRuntime, TotalRuntime float64
}

type ReviewCandidate struct {
	ID      string
	Finding *pyjson.Object // Validated reviewprotocol finding, hashed in its original form.
}

// NewReviewPublication projects validated protocol candidates and sanitizes
// optional worktree telemetry before passing the result to the store.
func NewReviewPublication(job *ReviewExecution, document, request, decisions, metrics *pyjson.Object, candidates []any) ReviewPublication {
	result := ReviewPublication{
		ExecutionID: job.ExecutionID, ResultSHA256: job.ResultSHA256, Document: document, Request: request,
		Decisions:  make(map[string]ReviewLensDecision, len(decisions.Fields)),
		Candidates: make([]ReviewCandidate, 0, len(candidates)),
	}
	for _, f := range decisions.Fields {
		decision := reviewObject(f.Value)
		reason, _ := decision.Get("reason").(string)
		if strings.TrimSpace(reason) == "" || strings.ContainsRune(reason, 0) {
			reason = ""
		}
		result.Decisions[f.Key] = ReviewLensDecision{Launched: decision.Get("launched") == true, Reason: reason}
	}
	for _, value := range candidates {
		candidate := value.(*pyjson.Object)
		result.Candidates = append(result.Candidates, ReviewCandidate{
			ID: candidate.Get("candidate_id").(string), Finding: reviewObject(candidate.Get("finding")),
		})
	}
	inputs := reviewObject(metrics.Get("input_bytes_by_lens"))
	stages := reviewObject(metrics.Get("model_calls_by_stage"))
	result.Metrics.InputBytes = make(map[string]int64, len(inputs.Fields))
	for _, f := range inputs.Fields {
		if n, valid := reviewMetricInt(f.Value, math.MaxInt64-result.Metrics.TotalInputBytes); valid {
			result.Metrics.InputBytes[f.Key] = n
			result.Metrics.TotalInputBytes += n
		}
	}
	runtime := func(key string) float64 {
		value := metrics.Get(key)
		if seconds, ok := value.(float64); ok && seconds >= 0 && !math.IsInf(seconds, 1) {
			return seconds
		}
		n, _ := reviewMetricInt(value, math.MaxInt64)
		return float64(n)
	}
	calls := func(value any) int64 {
		n, _ := reviewMetricInt(value, math.MaxInt32)
		return n
	}
	m := &result.Metrics
	m.ReviewedDiffBytes, _ = reviewMetricInt(metrics.Get("reviewed_diff_bytes"), math.MaxInt64)
	m.CallCount = calls(metrics.Get("model_call_count"))
	m.FloorCalls, m.OptionalCalls, m.ManagerCalls = calls(stages.Get("floor")), calls(stages.Get("optional")), calls(stages.Get("manager"))
	m.QueueWait, m.FloorRuntime, m.OptionalRuntime = runtime("queue_wait_seconds"), runtime("floor_runtime_seconds"), runtime("optional_runtime_seconds")
	m.ManagerRuntime, m.TotalRuntime = runtime("manager_runtime_seconds"), runtime("total_runtime_seconds")
	return result
}

func (tx *ReviewTx) PersistReviewResult(publication ReviewPublication) error {
	id, document, request := publication.ExecutionID, publication.Document, publication.Request
	mode, present := request.Lookup("review_mode")
	if !present {
		mode = "initial"
	}
	external, err := reviewJSON(document.Get("unverifiable_external"))
	if err != nil {
		return err
	}
	m := publication.Metrics
	_, err = tx.tx.Exec(reviewContext, `INSERT INTO review_results (
	execution_id,review_mode,status,blocker_kind,summary,result_sha256,unverifiable_external,
	reviewed_diff_bytes,total_input_bytes,model_call_count,floor_model_calls,optional_model_calls,
	manager_model_calls,queue_wait_seconds,floor_runtime_seconds,optional_runtime_seconds,
	manager_runtime_seconds,total_runtime_seconds)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
	ON CONFLICT (execution_id) DO NOTHING`, id, mode, document.Get("status"), document.Get("blocker_kind"), document.Get("summary"), publication.ResultSHA256, external,
		m.ReviewedDiffBytes, m.TotalInputBytes, m.CallCount, m.FloorCalls, m.OptionalCalls, m.ManagerCalls, m.QueueWait, m.FloorRuntime, m.OptionalRuntime, m.ManagerRuntime, m.TotalRuntime)
	if err != nil {
		return err
	}
	var recorded string
	if err = tx.tx.QueryRow(reviewContext, "SELECT result_sha256 FROM review_results WHERE execution_id=$1", id).Scan(&recorded); err != nil {
		return err
	}
	if publication.ResultSHA256 == nil || recorded != *publication.ResultSHA256 {
		return reviewprotocol.NewError(reviewprotocol.ClassRuntimeError, "execution already has a different durable review result")
	}
	profile, err := reviewprotocol.RequestSpecification(request)
	if err != nil {
		return err
	}
	floor := map[string]bool{}
	for _, name := range reviewArray(profile.Get("floor")) {
		floor[name.(string)] = true
	}
	for _, value := range reviewArray(request.Get("lenses")) {
		name := value.(string)
		tier, state, reason := "optional", "skipped", "skipped: no launch decision"
		if floor[name] {
			tier, state, reason = "floor", "launched", "mandatory floor lens"
		} else {
			d := publication.Decisions[name]
			if d.Launched {
				state = "launched"
				reason = "launched: no valid reason recorded"
			}
			if d.Reason != "" {
				reason = d.Reason
			}
		}
		var lensInput any
		if n, ok := m.InputBytes[name]; ok {
			lensInput = n
		}
		_, err = tx.tx.Exec(reviewContext, `INSERT INTO review_result_lenses (execution_id,lens,tier,launch_state,reason,input_bytes) VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, id, name, tier, state, reason, lensInput)
		if err != nil {
			return err
		}
	}
	for _, field := range reviewObject(request.Get("dropped_lenses")).Fields {
		_, err = tx.tx.Exec(reviewContext, `INSERT INTO review_result_lenses (execution_id,lens,tier,launch_state,reason,input_bytes) VALUES ($1,$2,'optional','skipped',$3,NULL) ON CONFLICT DO NOTHING`, id, field.Key, field.Value)
		if err != nil {
			return err
		}
	}
	for ordinal, value := range reviewArray(document.Get("verification")) {
		_, err = tx.tx.Exec(reviewContext, `INSERT INTO review_result_verifications (execution_id,ordinal,verification) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, id, ordinal, value)
		if err != nil {
			return err
		}
	}
	byID := map[string]*pyjson.Object{}
	for _, candidate := range publication.Candidates {
		byID[candidate.ID] = candidate.Finding
	}

	for _, value := range reviewArray(document.Get("dispositions")) {
		d := value.(*pyjson.Object)
		candidate := byID[d.Get("candidate_id").(string)]
		if candidate == nil {
			candidate = pyjson.O()
		}
		result := pyjson.O()
		var resultHash any
		ordinal := d.Get("result_finding_index")
		category := ""
		if d.Get("disposition") == "accepted_must_fix" {
			category = "must_fix"
		} else if d.Get("disposition") == "accepted_optional" {
			category = "optional"
		}
		if category != "" {
			result = reviewArray(document.Get(category))[reviewInt(ordinal)].(*pyjson.Object)
			resultHash, err = reviewprotocol.FindingSHA256(result)
			if err != nil {
				return err
			}
		}
		sources := []string{}
		for _, name := range reviewArray(d.Get("source_lenses")) {
			sources = append(sources, name.(string))
		}
		args := []any{id, d.Get("candidate_id"), sources, d.Get("disposition"), d.Get("reason"), resultHash, nullableReviewInt(ordinal)}
		for _, finding := range []*pyjson.Object{candidate, result} {
			for _, key := range []string{"id", "title", "description", "location", "severity", "evidence", "contract"} {
				args = append(args, finding.Get(key))
			}
		}
		_, err = tx.tx.Exec(reviewContext, `INSERT INTO review_finding_dispositions (
		execution_id,candidate_id,source_lenses,disposition,reason,result_finding_sha256,finding_ordinal,
		finding_id,title,description,location,severity,evidence,contract,result_finding_id,result_title,
		result_description,result_location,result_severity,result_evidence,result_contract)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21) ON CONFLICT DO NOTHING`, args...)
		if err != nil {
			return err
		}
	}
	return nil
}

// Optional metrics are worktree data. Bind only integers representable by the
// target column, including each lens input's contribution to the total.
func reviewMetricInt(value any, limit int64) (int64, bool) {
	var n int64
	switch v := value.(type) {
	case int:
		n = int64(v)
	case int64:
		n = v
	case *big.Int:
		if !v.IsInt64() {
			return 0, false
		}
		n = v.Int64()
	default:
		return 0, false
	}
	if n < 0 || n > limit {
		return 0, false
	}
	return n, true
}

func nullableReviewInt(value any) any {
	if value == nil {
		return nil
	}
	return reviewInt(value)
}
