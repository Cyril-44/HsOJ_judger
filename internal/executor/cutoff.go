package executor

import (
	"sync"

	"github.com/cyril/HsOJ_judger/internal/judge"
)

// caseCutoff belongs to one runCases call. Queue consumers check it at admission
// and again at the execution slot. A case admitted to execute keeps its result.
type caseCutoff struct {
	mu     sync.Mutex
	groups map[int]*cutoffGroup
}

type cutoffGroup struct {
	min               bool
	minZero           bool
	nonFull           bool
	dependencyBlocked bool
	dependents        map[int]*cutoffGroup
}

func newCaseCutoff(tests []judge.TestCase) *caseCutoff {
	s := &caseCutoff{groups: make(map[int]*cutoffGroup)}
	for _, test := range tests {
		if test.Group <= 0 {
			continue
		}
		if g := s.groups[test.Group]; g != nil {
			g.min = g.min && test.Scoring == judge.ScoringMin
		} else {
			s.groups[test.Group] = &cutoffGroup{min: test.Scoring == judge.ScoringMin}
		}
	}
	for _, test := range tests {
		g := s.groups[test.Group]
		if g == nil {
			continue
		}
		for _, dep := range test.DependsOn {
			parent := s.groups[dep]
			if parent == nil {
				continue
			}
			if parent.dependents == nil {
				parent.dependents = make(map[int]*cutoffGroup)
			}
			parent.dependents[test.Group] = g
		}
	}
	return s
}

func (s *caseCutoff) skipReason(group int) string {
	g := s.groups[group]
	if g == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if g.dependencyBlocked {
		return "subtask dependency failed"
	}
	if g.minZero {
		return "minimum subtask score is already zero"
	}
	return ""
}

func (s *caseCutoff) finish(group int, result judge.CaseResult) {
	g := s.groups[group]
	if g == nil {
		return
	}
	switch result.Verdict {
	case judge.VerdictAccepted:
		if result.Score == 100 {
			return
		}
	case judge.VerdictWrongAnswer, judge.VerdictTimeLimit, judge.VerdictMemoryLimit,
		judge.VerdictOutputLimit, judge.VerdictRuntimeError:
	default:
		// Infrastructure failures and cancellation do not trigger cutoffs.
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if g.min && result.Score == 0 {
		g.minZero = true
	}
	if g.nonFull {
		return
	}
	g.nonFull = true
	if len(g.dependents) == 0 {
		return
	}
	// Each group's outgoing edges are followed at most once, even in cycles.
	pending := []*cutoffGroup{g}
	for len(pending) != 0 {
		group := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, child := range group.dependents {
			child.dependencyBlocked = true
			if !child.nonFull {
				child.nonFull = true
				pending = append(pending, child)
			}
		}
	}
}
