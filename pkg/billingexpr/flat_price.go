package billingexpr

import (
	"math"
	"slices"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
)

// FlatPrice describes an expression that can be quoted without request inputs.
// Token prices are keyed by the token variables explicitly priced.
type FlatPrice struct {
	Tokens   map[string]float64
	Fixed    *float64
	PerImage bool
}

var tokenPriceVars = []string{"p", "c", "cr", "cc", "cc1h", "cc12h", "img", "img_cr", "img_o", "ai", "ao"}

// QuoteFlatPrice reads a single-tier expression. A token price must name both
// the input and the output rate, since a missing one is unknown and not free.
func QuoteFlatPrice(expression string) (FlatPrice, bool) {
	if _, err := CompileFromCache(expression); err != nil {
		return FlatPrice{}, false
	}
	_, body := ParseExprVersion(expression)
	tree, err := parser.Parse(body)
	if err != nil {
		return FlatPrice{}, false
	}
	node := tree.Node
	perImage := false
	if product, ok := node.(*ast.BinaryNode); ok && product.Operator == "*" {
		switch {
		case flatPriceIdentifier(product.Left) == "image_count":
			node, perImage = product.Right, true
		case flatPriceIdentifier(product.Right) == "image_count":
			node, perImage = product.Left, true
		}
	}
	if tier, ok := node.(*ast.CallNode); ok && flatPriceIdentifier(tier.Callee) == "tier" && len(tier.Arguments) == 2 {
		if _, literal := tier.Arguments[0].(*ast.StringNode); !literal {
			return FlatPrice{}, false
		}
		node = tier.Arguments[1]
	}
	if fixed, ok := node.(*ast.CallNode); ok && flatPriceIdentifier(fixed.Callee) == "fixed" && len(fixed.Arguments) == 1 {
		amount, literal := requestRuleNumber(fixed.Arguments[0])
		if literal {
			return FlatPrice{Fixed: &amount, PerImage: perImage}, true
		}
	}
	if perImage {
		return FlatPrice{}, false
	}
	tokens, ok := tokenPrice(node)
	return FlatPrice{Tokens: tokens}, ok
}

// tokenPrice reads a sum of token variables times constants.
func tokenPrice(node ast.Node) (map[string]float64, bool) {
	tokens := make(map[string]float64, 4)
	if !addTokenRates(node, tokens) {
		return nil, false
	}
	_, input := tokens["p"]
	_, output := tokens["c"]
	if !input || !output {
		return nil, false
	}
	return tokens, true
}

func flatPriceIdentifier(node ast.Node) string {
	if identifier, ok := node.(*ast.IdentifierNode); ok {
		return identifier.Value
	}
	return ""
}

func addTokenRates(node ast.Node, tokens map[string]float64) bool {
	name, price := flatPriceIdentifier(node), 1.0
	if term, ok := node.(*ast.BinaryNode); ok {
		switch term.Operator {
		case "+":
			return addTokenRates(term.Left, tokens) && addTokenRates(term.Right, tokens)
		case "*":
			factor := term.Right
			name = flatPriceIdentifier(term.Left)
			if name == "" {
				name, factor = flatPriceIdentifier(term.Right), term.Left
			}
			var literal bool
			price, literal = requestRuleNumber(factor)
			if !literal {
				return false
			}
		}
	}
	if !slices.Contains(tokenPriceVars, name) {
		return false
	}
	tokens[name] += price
	return price >= 0 && !math.IsInf(tokens[name], 0)
}
