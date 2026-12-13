package reviewprotocol

import (
	"github.com/uuta/sushisoup/internal/pyjson"
	"github.com/uuta/sushisoup/internal/pytext"
)

func ValidateOptionalRouting(value any, candidates []string) (*pyjson.Object, error) {
	doc, ok := value.(*pyjson.Object)
	if !ok || !shape(doc, "decisions") {
		return nil, NewError(ClassValueError, "optional routing must contain only decisions")
	}
	decisions, ok := doc.Get("decisions").([]any)
	if !ok {
		return nil, NewError(ClassValueError, "optional routing decisions must be a list")
	}
	byLens := pyjson.O()
	for _, value := range decisions {
		d, ok := value.(*pyjson.Object)
		if !ok || !shape(d, "lens", "launch", "reason") {
			return nil, NewError(ClassValueError, "invalid optional routing decision")
		}
		name, isName := d.Get("lens").(string)
		_, isBool := d.Get("launch").(bool)
		_, duplicate := byLens.Lookup(name)
		if !isName || !isBool || !nonempty(d.Get("reason")) || duplicate {
			return nil, NewError(ClassValueError, "invalid optional routing decision")
		}
		byLens.Set(name, pyjson.O("launch", d.Get("launch"), "reason", pytext.Strip(d.Get("reason").(string))))
	}
	if !shape(byLens, candidates...) {
		return nil, NewError(ClassValueError, "optional routing must decide every manager_high_risk candidate exactly once")
	}
	return byLens, nil
}
