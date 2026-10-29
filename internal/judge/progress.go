package judge

import (
	"errors"
	"math"
)

const MessageTypeJobProgress = "judge.job_progress"
const (
	ProgressCompiling    = "compiling"
	ProgressCompiled     = "compiled"
	ProgressCaseStarted  = "case_started"
	ProgressCaseFinished = "case_finished"
)

// JobProgress carries bounded status/metrics only, never testcase contents or
// program output. Identity matches the eventual terminal result.
type JobProgress struct {
	JobID   string        `json:"job_id"`
	RunID   string        `json:"run_id"`
	Attempt int           `json:"attempt"`
	Phase   string        `json:"phase"`
	Case    *CaseProgress `json:"case,omitempty"`
}
type CaseProgress struct {
	CaseID       string  `json:"case_id"`
	CaseNo       int     `json:"case_no"`
	Verdict      string  `json:"verdict,omitempty"`
	Score        float64 `json:"score,omitempty"`
	StageATimeMS *int64  `json:"stage_a_time_ms,omitempty"`
	StageBTimeMS *int64  `json:"stage_b_time_ms,omitempty"`
	TimeMS       int64   `json:"time_ms,omitempty"`
	WallTimeMS   int64   `json:"wall_time_ms,omitempty"`
	MemoryKB     int64   `json:"memory_kb,omitempty"`
}

func (p JobProgress) Validate() error {
	if !safeIDPattern.MatchString(p.JobID) || !safeIDPattern.MatchString(p.RunID) || p.Attempt < 1 {
		return errors.New("invalid progress identity")
	}
	if p.Phase == ProgressCompiling || p.Phase == ProgressCompiled {
		if p.Case != nil {
			return errors.New("compilation progress cannot carry a case")
		}
		return nil
	}
	if p.Phase != ProgressCaseStarted && p.Phase != ProgressCaseFinished {
		return errors.New("invalid progress phase")
	}
	c := p.Case
	if c == nil || !safeIDPattern.MatchString(c.CaseID) || c.CaseNo < 1 || c.TimeMS < 0 || c.WallTimeMS < 0 || c.MemoryKB < 0 || math.IsNaN(c.Score) || math.IsInf(c.Score, 0) || c.Score < 0 || c.Score > 100 || !validStageTimes(c.TimeMS, c.StageATimeMS, c.StageBTimeMS) {
		return errors.New("invalid case progress")
	}
	if p.Phase == ProgressCaseStarted {
		if c.Verdict != "" || c.Score != 0 || c.TimeMS != 0 || c.WallTimeMS != 0 || c.MemoryKB != 0 || c.StageATimeMS != nil || c.StageBTimeMS != nil {
			return errors.New("started case cannot carry a result")
		}
		return nil
	}
	switch c.Verdict {
	case "accepted", "wrong_answer", "time_limit", "memory_limit", "output_limit_exceeded", "runtime_error", "compile_error", "system_error", "skipped", "uke":
		return nil
	}
	return errors.New("invalid progress verdict")
}
