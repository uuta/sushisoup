package reviewprotocol_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/reviewprotocol"
)

func TestReviewTextProtocolTablesGolden(t *testing.T) {
	reviewSemanticParity(t)
}
func reviewSemanticParity(t *testing.T) {
	raw := readGolden(t, "review_text_protocol_tables_golden_test-1")
	decoded, err := pyjson.Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	for index, value := range decoded.([]any) {
		c := value.(*pyjson.Object)
		op := c.Get("op").(string)
		args := c.Get("args").([]any)
		t.Run(fmt.Sprintf("%03d-%s", index, op), func(t *testing.T) {
			var result any
			var err error
			switch op {
			case "external":
				result = reviewprotocol.ExternalRequirement(args[0])
			case "external-normalize":
				result = reviewprotocol.NormalizeExternalRequirements(args[0].(*pyjson.Object))
			case "summary":
				result = reviewprotocol.SummaryRestatement(args[0].(string), []string{"f1", "sec-1"})
			case "severity":
				result, err = reviewprotocol.SeverityRank(args[0])
			case "manager":
				result, err = reviewprotocol.ValidateManagerResult(args[0], args[1].([]any), args[2].(bool))
			case "normalize":
				result, err = reviewprotocol.NormalizeReviewResult(args[0].(*pyjson.Object), args[1].(*pyjson.Object))
			case "specification":
				result, err = reviewprotocol.ValidateSpecification(args[0])
			case "request":
				result, err = reviewprotocol.ValidateRequest(args[0])
			case "routing":
				names := []string{}
				for _, v := range args[1].([]any) {
					names = append(names, v.(string))
				}
				result, err = reviewprotocol.ValidateOptionalRouting(args[0], names)
			case "optional":
				var routing *pyjson.Object
				if args[2] != nil {
					routing = args[2].(*pyjson.Object)
				}
				launched, decisions, e := reviewprotocol.SelectOptionalLenses(args[0].(*pyjson.Object), args[1].(*pyjson.Object), routing)
				result = []any{launched, decisions}
				err = e
			default:
				t.Fatal(op)
			}
			if want, present := c.Lookup("error"); present {
				var typed *reviewprotocol.Error
				if !errors.As(err, &typed) || typed.Class != want {
					t.Fatalf("want error %v, got %v", want, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !pyjson.Equal(result, c.Get("result")) {
				got, _ := pyjson.Encode(result, pyjson.Unicode)
				want, _ := pyjson.Encode(c.Get("result"), pyjson.Unicode)
				t.Fatalf("want %s\ngot %s", want, got)
			}
		})
	}
}
