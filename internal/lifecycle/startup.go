package lifecycle

import (
	"fmt"
	"io"
)

// WriteStartupLine writes the one line gostack prints when it starts: its name
// and version. It prints nothing about LocalStack, whatever the environment
// holds, including LOCALSTACK_AUTH_TOKEN and LOCALSTACK_API_KEY.
func WriteStartupLine(w io.Writer, version string) {
	_, _ = fmt.Fprintf(w, "gostack %s\n", version)
}
