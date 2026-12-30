package pmservice

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uuta/sushisoup/internal/herdr"
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/store"
)

func fixtureJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := pyjson.EncodeEvidence(value, pyjson.Unicode)
	require.NoError(t, err)
	return raw
}

func fixtureRow[T any](t *testing.T, row *pyjson.Object) *T {
	t.Helper()
	if row == nil {
		return nil
	}
	var result T
	require.NoError(t, json.Unmarshal(fixtureJSON(t, row), &result))
	if run, ok := any(&result).(*store.PMRun); ok && run.RunID == "" {
		run.RunID = fixtureRunID(run.Issue)
	}
	return &result
}

func fixtureRows[T any](t *testing.T, rows []*pyjson.Object) []*T {
	t.Helper()
	result := make([]*T, 0, len(rows))
	for _, row := range rows {
		result = append(result, fixtureRow[T](t, row))
	}
	return result
}

func fixtureDelivery(t *testing.T, row *pyjson.Object) herdr.Delivery {
	t.Helper()
	result, err := herdr.DeliveryEvidence(row)
	require.NoError(t, err)
	return result
}

func fixtureRunID(issue int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", issue) }
