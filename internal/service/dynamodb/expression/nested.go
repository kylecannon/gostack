package expression

// The top-level attribute names an expression reads or writes below: a path
// such as a.b or a[0] names a. DynamoDB Local refuses such a path when its
// top-level attribute is a key attribute of the table or of one of its
// indexes (LocalDBValidatorUtils.validateNoNestedAccessToKeyAttributeInExpression),
// and these are the sets it checks.

// NestedNames returns the top-level name of every path of c that reaches below
// it, in the order c names them; a name may repeat.
func NestedNames(c Condition) []string {
	cc, ok := c.(*condition)
	if !ok {
		return nil
	}

	return nestedOf(cc.root, nil)
}

// NestedNames returns the top-level name of every path of the key condition
// that reaches below it.
func (k *KeyText) NestedNames() []string {
	if k == nil {
		return nil
	}

	return nestedOf(k.c, nil)
}

// NestedNames returns the top-level name of every path the update expression
// writes or reads that reaches below it, targets first, then operands, in the
// order the expression lists its actions.
func (u *UpdateExpr) NestedNames() []string {
	if u == nil {
		return nil
	}

	var names []string

	for _, a := range u.actions {
		names = appendNested(names, a.target.path)
	}

	for _, a := range u.actions {
		names = appendUpdateOperand(names, a.rhs)
	}

	return names
}

// NestedPaths returns the top-level name of every path in paths that reaches
// below it.
func NestedPaths(paths []Path) []string {
	var names []string
	for _, p := range paths {
		names = appendNested(names, p)
	}

	return names
}

func nestedOf(c *cond, names []string) []string {
	_ = walkOperands(c, func(o *operand) error {
		names = appendOperand(names, o)

		return nil
	})

	return names
}

func appendOperand(names []string, o *operand) []string {
	switch o.kind {
	case opPath:
		return appendNested(names, o.path)
	case opFunc:
		for _, arg := range o.args {
			names = appendOperand(names, arg)
		}
	default:
	}

	return names
}

func appendUpdateOperand(names []string, o *updateOperand) []string {
	if o == nil {
		return names
	}

	if o.path != nil {
		names = appendNested(names, o.path.path)
	}

	for _, arg := range o.args {
		names = appendUpdateOperand(names, arg)
	}

	return names
}

func appendNested(names []string, p Path) []string {
	if len(p) > 1 {
		names = append(names, p[0].Name)
	}

	return names
}
