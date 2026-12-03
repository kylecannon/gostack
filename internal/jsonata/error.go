package jsonata

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Error is a JSONata error: a code from the JSONata error catalogue, the
// message the catalogue gives it, and the fields the message is built from.
type Error struct {
	Code     string
	Message  string
	Position int // offset in the expression, in UTF-16 code units
	Token    any
	Value    any
	Value2   any
	Index    any
	Type     string // T0412: the type the array must hold
	Exp      any    // D3061: the exponent
	Function string // D3140: the function name
	Err      *Error // D3120, D3121: the error raised inside $eval, the innermost one when $eval nests

	hasPosition bool
	text        string // D3137, D3141: the message argument
	// budget is the memory budget in bytes a D2015 or D2017 ran out of,
	// when that and not one value's length is what failed.
	budget int
}

func (e *Error) Error() string {
	if e.Message == "" {
		e.populate()
	}
	return e.Code + ": " + e.Message
}

// HasPosition reports whether the error carries a position.
func (e *Error) HasPosition() bool { return e.hasPosition }

func (e *Error) setPosition(p int) {
	e.Position = p
	e.hasPosition = true
}

var (
	rawField    = regexp.MustCompile(`\{\{\{([^}]+)}}}`)
	quotedField = regexp.MustCompile(`\{\{([^}]+)}}`)
)

// populate fills Message from the catalogue, as populateMessage does.
func (e *Error) populate() {
	if e.budget > 0 {
		e.Message = "The memory budget of " + strconv.Itoa(e.budget) + " bytes for one evaluation was exceeded."
		return
	}
	template, ok := errorCodes[e.Code]
	if !ok {
		return
	}
	msg := rawField.ReplaceAllStringFunc(template, func(m string) string {
		return rawString(e.field(m[3 : len(m)-3]))
	})
	msg = quotedField.ReplaceAllStringFunc(msg, func(m string) string {
		return quotedString(e.field(m[2 : len(m)-2]))
	})
	e.Message = msg
}

func (e *Error) field(name string) any {
	switch name {
	case "token":
		return e.Token
	case "value":
		return e.Value
	case "value2":
		return e.Value2
	case "index":
		return e.Index
	case "type":
		if e.Type == "" {
			return nil
		}
		return e.Type
	case "exp":
		return e.Exp
	case "functionName":
		if e.Function == "" {
			return nil
		}
		return e.Function
	case "message":
		return e.text
	}
	return nil
}

// rawString is String(x) as a template literal would write it.
func rawString(v any) string {
	switch t := v.(type) {
	case nil:
		return "undefined"
	case string:
		return t
	case float64:
		return formatJSNumber(t)
	case bool:
		if t {
			return "true"
		}
		return "false"
	case Null:
		return "null"
	}
	s, _ := stringify(v, false, bytesFor(DefaultMaxLength))
	return s
}

// maxMessageValue bounds the text an error message quotes from a value.
// Past it the text is cut and ends in "...", so that an error about a huge
// value, or a $eval error quoting the error inside it, stays small.
const maxMessageValue = 4096

// quotedString is JSON.stringify(x), with "undefined" for undefined, cut
// to maxMessageValue bytes.
func quotedString(v any) string {
	switch t := v.(type) {
	case nil:
		return "undefined"
	case float64:
		if math.IsInf(t, 0) || math.IsNaN(t) {
			return "null"
		}
		return formatJSNumber(t)
	case *lambda, *native, *goFunc:
		return "{}"
	case string:
		if len(t) > maxMessageValue {
			var b strings.Builder
			writeJSONString(&b, truncateUTF8(t, maxMessageValue))
			return b.String() + "..."
		}
	default:
	}
	var b strings.Builder
	err := writeJSON(&b, v, false, 0, maxMessageValue)
	if err == nil && b.Len() <= maxMessageValue {
		return b.String()
	}
	e := asError(err)
	if e != nil && e.Code == "D1001" {
		return "null"
	}
	return truncateUTF8(b.String(), maxMessageValue) + "..."
}

// truncateUTF8 cuts s to at most n bytes without splitting a character.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// errorCodes is jsonata-js's error catalogue.
var errorCodes = map[string]string{
	"S0101": "String literal must be terminated by a matching quote",
	"S0102": "Number out of range: {{token}}",
	"S0103": "Unsupported escape sequence: \\{{token}}",
	"S0104": "The escape sequence \\u must be followed by 4 hex digits",
	"S0105": "Quoted property name must be terminated with a backquote (`)",
	"S0106": "Comment has no closing tag",
	"S0107": "Template string must be terminated with {{value}}",
	"S0108": "A } in template string text must be escaped as \\}",
	"S0201": "Syntax error: {{token}}",
	"S0202": "Expected {{value}}, got {{token}}",
	"S0203": "Expected {{value}} before end of expression",
	"S0204": "Unknown operator: {{token}}",
	"S0205": "Unexpected token: {{token}}",
	"S0206": "Unknown expression type: {{token}}",
	"S0207": "Unexpected end of expression",
	"S0208": "Parameter {{value}} of function definition must be a variable name (start with $)",
	"S0209": "A predicate cannot follow a grouping expression in a step",
	"S0210": "Each step can only have one grouping expression",
	"S0211": "The symbol {{token}} cannot be used as a unary operator",
	"S0212": "The left side of := must be a variable name (start with $)",
	"S0213": "The literal value {{value}} cannot be used as a step within a path expression",
	"S0214": "The right side of {{token}} must be a variable name (start with $)",
	"S0215": "A context variable binding must precede any predicates on a step",
	"S0216": "A context variable binding must precede the 'order-by' clause on a step",
	"S0217": "The object representing the 'parent' cannot be derived from this expression",
	"S0301": "Empty regular expressions are not allowed",
	"S0302": "No terminating / in regular expression",
	// S0303 is not in jsonata-js, where an invalid pattern raises a JavaScript
	// SyntaxError. It also covers lookaround and backreferences, which RE2 lacks.
	"S0303": "The regular expression is invalid or uses lookaround or backreferences, which are not " +
		"supported: {{value}}",
	"S0402": "Choice groups containing parameterized types are not supported",
	"S0401": "Type parameters can only be applied to functions and arrays",
	"S0500": "Attempted to evaluate an expression containing syntax error(s)",
	"T0410": "Argument {{index}} of function {{token}} does not match function signature",
	"T0411": "Context value is not a compatible type with argument {{index}} of function {{token}}",
	"T0412": "Argument {{index}} of function {{token}} must be an array of {{type}}",
	"D1001": "Number out of range: {{value}}",
	"D1002": "Cannot negate a non-numeric value: {{value}}",
	"T1003": "Key in object structure must evaluate to a string; got: {{value}}",
	"D1004": "Regular expression matches zero length string",
	"T1005": "Attempted to invoke a non-function. Did you mean ${{{token}}}?",
	"T1006": "Attempted to invoke a non-function",
	"T1007": "Attempted to partially apply a non-function. Did you mean ${{{token}}}?",
	"T1008": "Attempted to partially apply a non-function",
	"D1009": "Multiple key definitions evaluate to same key: {{value}}",
	"D1010": "Attempted to access the Javascript object prototype",
	"T1010": "The matcher function argument passed to function {{token}} does not return the correct object structure",
	"D1011": "Stack overflow. Check for non-terminating recursive function.  Consider rewriting as tail-recursive",
	"D1012": "Evaluation timeout after {{value}} milliseconds. Check for infinite loop",
	"D1013": "Object property names starting with _jsonata_ are reserved for internal use: {{value}}",
	"D1014": "The location in a transform expression can only match objects in the copy that is being transformed",
	// D1015 is not in jsonata-js, which builds the cyclic object and fails
	// later with a JavaScript TypeError when anything serializes it.
	"D1015": "The update clause of the transform expression would make an object contain itself",
	"T2001": "The left side of the {{token}} operator must evaluate to a number",
	"T2002": "The right side of the {{token}} operator must evaluate to a number",
	"T2003": "The left side of the range operator (..) must evaluate to an integer",
	"T2004": "The right side of the range operator (..) must evaluate to an integer",
	"D2005": "The left side of := must be a variable name (start with $)",
	"T2006": "The right side of the function application operator ~> must be a function",
	"T2007": "Type mismatch when comparing values {{value}} and {{value2}} in order-by clause",
	"T2008": "The expressions within an order-by clause must evaluate to numeric or string values",
	"T2009": "The values {{value}} and {{value2}} either side of operator {{token}} must be of the same data type",
	"T2010": "The expressions either side of operator {{token}} must evaluate to numeric or string values",
	"T2011": "The insert/update clause of the transform expression must evaluate to an object: {{value}}",
	"T2012": "The delete clause of the transform expression must evaluate to a string or array of strings: {{value}}",
	"T2013": "The transform expression clones the input object using the $clone() function.  This has " +
		"been overridden in the current scope by a non-function.",
	"D2014": "The size of the sequence allocated by the range operator (..) must not exceed 1e7.  " +
		"Attempted to allocate {{value}}.",
	"D2015": "The maximum sequence length of {{value}} was exceeded.",
	"D2016": "The size of the string requested by the $pad function must not exceed 1e7.  Attempted to " +
		"allocate {{value}}.",
	// D2017 is not in jsonata-js, where a string past the engine's limit
	// raises a JavaScript RangeError.
	"D2017": "The maximum string length of {{value}} bytes was exceeded.",
	"D3001": "Attempting to invoke string function on Infinity or NaN",
	"D3010": "Second argument of replace function cannot be an empty string",
	"D3011": "Fourth argument of replace function must evaluate to a positive number",
	"D3012": "Attempted to replace a matched string with a non-string value",
	"D3020": "Third argument of split function must evaluate to a positive number",
	"D3030": "Unable to cast value to a number: {{value}}",
	"D3040": "Third argument of match function must evaluate to a positive number",
	"D3050": "The second argument of reduce function must be a function with at least two arguments",
	"D3060": "The sqrt function cannot be applied to a negative number: {{value}}",
	"D3061": "The power function has resulted in a value that cannot be represented as a JSON number: " +
		"base={{value}}, exponent={{exp}}",
	"D3070": "The single argument form of the sort function can only be applied to an array of strings " +
		"or an array of numbers.  Use the second argument to specify a comparison function",
	"D3080": "The picture string must only contain a maximum of two sub-pictures",
	"D3081": "The sub-picture must not contain more than one instance of the 'decimal-separator' character",
	"D3082": "The sub-picture must not contain more than one instance of the 'percent' character",
	"D3083": "The sub-picture must not contain more than one instance of the 'per-mille' character",
	"D3084": "The sub-picture must not contain both a 'percent' and a 'per-mille' character",
	"D3085": "The mantissa part of a sub-picture must contain at least one character that is either an " +
		"'optional digit character' or a member of the 'decimal digit family'",
	"D3086": "The sub-picture must not contain a passive character that is preceded by an active " +
		"character and that is followed by another active character",
	"D3087": "The sub-picture must not contain a 'grouping-separator' character that appears adjacent " +
		"to a 'decimal-separator' character",
	"D3088": "The sub-picture must not contain a 'grouping-separator' at the end of the integer part",
	"D3089": "The sub-picture must not contain two adjacent instances of the 'grouping-separator' character",
	"D3090": "The integer part of the sub-picture must not contain a member of the 'decimal digit " +
		"family' that is followed by an instance of the 'optional digit character'",
	"D3091": "The fractional part of the sub-picture must not contain an instance of the 'optional " +
		"digit character' that is followed by a member of the 'decimal digit family'",
	"D3092": "A sub-picture that contains a 'percent' or 'per-mille' character must not contain a " +
		"character treated as an 'exponent-separator'",
	"D3093": "The exponent part of the sub-picture must comprise only of one or more characters that " +
		"are members of the 'decimal digit family'",
	"D3100": "The radix of the formatBase function must be between 2 and 36.  It was given {{value}}",
	"D3110": "The argument of the toMillis function must be an ISO 8601 formatted timestamp. Given {{value}}",
	"D3120": "Syntax error in expression passed to function eval: {{value}}",
	"D3121": "Dynamic error evaluating the expression passed to function eval: {{value}}",
	"D3130": "Formatting or parsing an integer as a sequence starting with {{value}} is not supported " +
		"by this implementation",
	"D3131": "In a decimal digit pattern, all digits must be from the same decimal group",
	"D3132": "Unknown component specifier {{value}} in date/time picture string",
	"D3133": "The 'name' modifier can only be applied to months and days in the date/time picture " +
		"string, not {{value}}",
	"D3134": "The timezone integer format specifier cannot have more than four digits",
	"D3135": "No matching closing bracket ']' in date/time picture string",
	"D3136": "The date/time picture string is missing specifiers required to parse the timestamp",
	"D3137": "{{{message}}}",
	"D3138": "The $single() function expected exactly 1 matching result.  Instead it matched more.",
	"D3139": "The $single() function expected exactly 1 matching result.  Instead it matched 0.",
	"D3140": "Malformed URL passed to ${{{functionName}}}(): {{value}}",
	"D3141": "{{{message}}}",
	"D3142": "A width modifier in a date/time picture string cannot be greater than 100: {{value}}",
	// D3143 is gostack's own: jsonata-js has no bound and takes time
	// quadratic in the picture's length to format with it.
	"D3143": "A picture string that formats a number cannot be longer than {{value}} characters, " +
		"or ask for more digits or grouping separators than that",
}
