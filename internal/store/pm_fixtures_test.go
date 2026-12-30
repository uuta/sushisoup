package store

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
)

func fixtureProtocol(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := pyjson.EncodeEvidence(value, pyjson.Unicode)
	require.NoError(t, err)
	return raw
}

func fixturePMRow[T any](t *testing.T, row *pyjson.Object) *T {
	t.Helper()
	result, err := convertRow[T](row, nil)
	require.NoError(t, err)
	return result
}

func fixtureTerminalReceipt(t *testing.T, value *pyjson.Object) *DeliveryReceipt {
	t.Helper()
	evidence, err := herdr.DeliveryEvidence(value)
	require.NoError(t, err)
	return &DeliveryReceipt{Delivery: evidence}
}

func (s *Store) reviewRun(repo string, issue int) (*pyjson.Object, error) {
	return reviewOne(s.conn, "SELECT * FROM agent_runs WHERE repository_full_name=$1 AND github_issue_number=$2", repo, issue)
}
