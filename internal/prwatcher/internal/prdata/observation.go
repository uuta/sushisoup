// Package prdata contains GitHub observations shared by the watcher and the resolution command.
package prdata

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/big"
	"time"

	"github.com/uuta/sushisoup/internal/prwatcher/internal/pyint"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
	"github.com/uuta/sushisoup/internal/store"
)

type ReviewThread struct {
	IsResolved, IsOutdated bool
	CommentIDs             []*big.Int
	ThreadID               string
}

type PRReality struct {
	ReviewJudgments              map[string][]ReviewComment
	Exists                       bool
	CreatedAt                    time.Time
	RollupKnown, RollupHasChecks bool
	MergeFacts                   *store.MergeObservation
	// Python int(data["number"]) is unbounded, like identities in Part 4.
	PRNumber                                       string
	HeadBranch                                     string
	Merged, CIGreen, MustFixReviewComments, Closed bool
	MustFixCommentKeys                             []string
	ReviewComments                                 []ReviewComment
	ReviewedLogins                                 []string
	Mergeable, HeadSHA, BaseBranch                 string
	ReviewThreads                                  []ReviewThread
	ReviewThreadsError                             string
	RequiredChecks                                 []RequiredCheck
}

// ReviewComment retains the JSON path/line values without coercion, as Python
// dataclass annotations do not enforce types. Numeric identities are unbounded.
type ReviewComment struct {
	CommentID, Body, Source                         string
	Path, Line                                      any
	Author, AuthorType, State, CreatedAt, CommitSHA string
	InReplyToID                                     *big.Int
}

func (c ReviewComment) GitHubCommentID() (*big.Int, error) {
	id, e := pyint.String(c.CommentID)
	if e == nil {
		n, _ := new(big.Int).SetString(id, 10)
		return n, nil
	}
	if !reviewprotocol.IsClass(e, reviewprotocol.ClassTypeError, reviewprotocol.ClassValueError) {
		return nil, e
	}
	digest := sha256.Sum256([]byte(c.CommentID))
	return big.NewInt(int64(binary.BigEndian.Uint64(digest[:8]))), nil
}
func (c ReviewComment) BodyHash() string { return fmt.Sprintf("%x", sha256.Sum256([]byte(c.Body))) }
func (c ReviewComment) StableKey() (string, error) {
	id, e := c.GitHubCommentID()
	if e != nil {
		return "", e
	}
	return id.String() + ":" + c.BodyHash()[:12], nil
}

type RequiredCheck struct {
	Name, State, Bucket, URL, Workflow, Description string
	Evidence                                        []*pyjson.Object
}

// FailureKey mirrors RequiredCheck.failure_key, including its exact head binding.
func (c RequiredCheck) FailureKey(head string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(head+"\n"+c.Name+"\n"+c.URL)))[:16]
}
