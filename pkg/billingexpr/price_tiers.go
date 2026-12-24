package billingexpr

import (
	"math"
	"slices"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
)

// PriceTier is one published rate table of a branching token expression.
type PriceTier struct {
	Label string
	// MinLen is exclusive and MaxLen inclusive. Nil means unbounded.
	MinLen, MaxLen *int64
	// TimeBased marks a tier that also depends on the time of the request.
	TimeBased bool
	// Standard marks the tier of a short request (len = 1), the one with the
	// highest input and then output price when it depends on the time.
	Standard bool
	Tokens   map[string]float64
}

var tierTokenVars = []string{"p", "c", "cr", "cc", "cc1h", "cc12h", "img", "img_cr", "img_o", "ai", "ao"}

// maxTierLen keeps length bounds exact in a float64.
const maxTierLen = 1 << 53

// QuotePriceTiers reads an expression that branches on len and time functions
// only and whose branches are all sums of token variables times constants. It
// refuses anything else. Tiers keep the order of the expression, one per
// continuous length range, and leave out branches no length can reach.
func QuotePriceTiers(expression string) ([]PriceTier, bool) {
	if _, err := CompileFromCache(expression); err != nil {
		return nil, false
	}
	_, body := ParseExprVersion(expression)
	tree, err := parser.Parse(body)
	if err != nil {
		return nil, false
	}
	root, ok := tree.Node.(*ast.ConditionalNode)
	if !ok {
		return nil, false
	}
	reader := tierReader{index: make(map[ast.Node]int)}
	if !reader.read(root) {
		return nil, false
	}

	// Between two neighbouring cuts every length condition is constant.
	slices.Sort(reader.cuts)
	cuts := append(slices.Compact(reader.cuts), math.MaxInt64)
	runs := make([][]PriceTier, len(reader.leaves))
	previous := int64(0)
	for _, upper := range cuts {
		lower := previous
		reached := make(map[int]bool)
		reader.reach(root, float64(lower+1), false, reached)
		for leaf := range reader.leaves {
			timed, ok := reached[leaf]
			if !ok {
				continue
			}
			if last := len(runs[leaf]) - 1; last >= 0 && *runs[leaf][last].MaxLen == lower && runs[leaf][last].TimeBased == timed {
				runs[leaf][last].MaxLen = &upper
				continue
			}
			tier := reader.leaves[leaf]
			tier.MinLen, tier.MaxLen, tier.TimeBased = &lower, &upper, timed
			runs[leaf] = append(runs[leaf], tier)
		}
		previous = upper
	}

	tiers := slices.Concat(runs...)
	var standard *PriceTier
	for i := range tiers {
		tier := &tiers[i]
		if *tier.MaxLen == math.MaxInt64 {
			tier.MaxLen = nil
		}
		if *tier.MinLen > 0 {
			continue
		}
		tier.MinLen = nil
		if standard == nil || tier.Tokens["p"] > standard.Tokens["p"] ||
			tier.Tokens["p"] == standard.Tokens["p"] && tier.Tokens["c"] > standard.Tokens["c"] {
			standard = tier
		}
	}
	standard.Standard = true
	return tiers, true
}

type tierReader struct {
	leaves []PriceTier
	index  map[ast.Node]int
	cuts   []int64
}

func (r *tierReader) read(node ast.Node) bool {
	if branch, ok := node.(*ast.ConditionalNode); ok {
		if _, _, ok := tierCondition(branch.Cond, 1); !ok {
			return false
		}
		ast.Find(branch.Cond, func(node ast.Node) bool {
			if _, bound, ok := lenComparison(node); ok {
				for _, cut := range []int64{int64(math.Floor(bound)), int64(math.Ceil(bound)) - 1} {
					if cut > 0 {
						r.cuts = append(r.cuts, cut)
					}
				}
			}
			return false
		})
		return r.read(branch.Exp1) && r.read(branch.Exp2)
	}
	leaf := PriceTier{Tokens: make(map[string]float64, 4)}
	sum := node
	if call, ok := node.(*ast.CallNode); ok && flatPriceIdentifier(call.Callee) == "tier" && len(call.Arguments) == 2 {
		label, literal := call.Arguments[0].(*ast.StringNode)
		if !literal {
			return false
		}
		leaf.Label, sum = label.Value, call.Arguments[1]
	}
	if !tokenRates(sum, leaf.Tokens, tierTokenVars) {
		return false
	}
	r.index[node] = len(r.leaves)
	r.leaves = append(r.leaves, leaf)
	return true
}

// reach records every leaf a request of this length can end in, and whether
// that depends on the time.
func (r *tierReader) reach(node ast.Node, length float64, timed bool, reached map[int]bool) {
	branch, ok := node.(*ast.ConditionalNode)
	if !ok {
		reached[r.index[node]] = timed
		return
	}
	canHold, canFail, _ := tierCondition(branch.Cond, length)
	timed = timed || canHold && canFail
	if canHold {
		r.reach(branch.Exp1, length, timed, reached)
	}
	if canFail {
		r.reach(branch.Exp2, length, timed, reached)
	}
}

// tierCondition evaluates a condition at one length. Time comparisons can both
// hold and fail. ok is false when the condition reads anything else.
func tierCondition(node ast.Node, length float64) (canHold, canFail, ok bool) {
	if timeCondition(node) {
		return true, true, true
	}
	if operator, bound, ok := lenComparison(node); ok {
		holds := false
		switch operator {
		case "<":
			holds = length < bound
		case "<=":
			holds = length <= bound
		case ">":
			holds = length > bound
		case ">=":
			holds = length >= bound
		case "==":
			holds = length == bound
		case "!=":
			holds = length != bound
		}
		return holds, !holds, true
	}
	switch node := node.(type) {
	case *ast.UnaryNode:
		if node.Operator == "!" || node.Operator == "not" {
			canHold, canFail, ok = tierCondition(node.Node, length)
			return canFail, canHold, ok
		}
	case *ast.BinaryNode:
		leftHold, leftFail, leftOK := tierCondition(node.Left, length)
		rightHold, rightFail, rightOK := tierCondition(node.Right, length)
		if !leftOK || !rightOK {
			return false, false, false
		}
		switch node.Operator {
		case "&&", "and":
			return leftHold && rightHold, leftFail || rightFail, true
		case "||", "or":
			return leftHold || rightHold, leftFail && rightFail, true
		}
	}
	return false, false, false
}

func lenComparison(node ast.Node) (operator string, bound float64, ok bool) {
	comparison, ok := node.(*ast.BinaryNode)
	if !ok {
		return "", 0, false
	}
	operator = comparison.Operator
	number := comparison.Right
	if flatPriceIdentifier(comparison.Left) != "len" {
		if flatPriceIdentifier(comparison.Right) != "len" {
			return "", 0, false
		}
		number = comparison.Left
		if flipped, ok := map[string]string{"<": ">", "<=": ">=", ">": "<", ">=": "<="}[operator]; ok {
			operator = flipped
		}
	}
	bound, ok = requestRuleNumber(number)
	return operator, bound, ok && bound <= maxTierLen && slices.Contains([]string{"<", "<=", ">", ">=", "==", "!="}, operator)
}

// timeCondition reports whether a condition reads time functions and nothing else.
func timeCondition(node ast.Node) bool {
	readsTime := false
	other := ast.Find(node, func(node ast.Node) bool {
		switch flatPriceIdentifier(node) {
		case "":
		case "hour", "minute", "weekday", "month", "day":
			readsTime = true
		default:
			return true
		}
		return false
	})
	return readsTime && other == nil
}
