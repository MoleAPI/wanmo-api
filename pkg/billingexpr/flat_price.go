package billingexpr

import (
	"math"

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
	tokens := make(map[string]float64, 4)
	if perImage || !flatTokenRates(node, tokens) {
		return FlatPrice{}, false
	}
	return FlatPrice{Tokens: tokens}, true
}

func flatPriceIdentifier(node ast.Node) string {
	if identifier, ok := node.(*ast.IdentifierNode); ok {
		return identifier.Value
	}
	return ""
}

func flatTokenRates(node ast.Node, tokens map[string]float64) bool {
	name, price := flatPriceIdentifier(node), 1.0
	if term, ok := node.(*ast.BinaryNode); ok {
		switch term.Operator {
		case "+":
			return flatTokenRates(term.Left, tokens) && flatTokenRates(term.Right, tokens)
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
	switch name {
	case "p", "c", "cr", "cc":
		tokens[name] += price
		return price >= 0 && !math.IsInf(tokens[name], 0)
	}
	return false
}
