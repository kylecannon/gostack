package lambda

import (
	"bufio"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/kylecannon/gostack/internal/container"
)

// dockerFlags is what LAMBDA_DOCKER_FLAGS adds to a function's container, as
// LocalStack's parse_additional_flags (container_client.py) reads the docker
// run flags it names.
type dockerFlags struct {
	// env is set over every other variable of the container, the function's
	// own included.
	env        map[string]string
	labels     map[string]string
	network    string
	platform   *container.Platform
	privileged bool
	user       string
	extraHosts []string
	dns        []netip.Addr
	ulimits    []container.Ulimit
	binds      []string
	ports      []container.PortBinding
}

// flagKind is one of the flags parse_additional_flags takes.
type flagKind int

const (
	flagAddHost flagKind = iota + 1
	flagEnv
	flagEnvFile
	flagComposeEnvFile
	flagLabel
	flagNetwork
	flagPlatform
	flagPrivileged
	flagPublish
	flagUlimit
	flagUser
	flagVolume
	flagDNS
)

// flagNames are the flags by every name they are written with; each takes a
// value but --privileged.
var flagNames = map[string]flagKind{
	"--add-host": flagAddHost, "--env": flagEnv, "-e": flagEnv, "--env-file": flagEnvFile,
	"--compose-env-file": flagComposeEnvFile, "--label": flagLabel, "-l": flagLabel, "--network": flagNetwork,
	"--platform": flagPlatform, "--privileged": flagPrivileged, "--publish": flagPublish, "-p": flagPublish,
	"--ulimit": flagUlimit, "--user": flagUser, "-u": flagUser, "--volume": flagVolume, "-v": flagVolume,
	"--dns": flagDNS,
}

// flagWord is one word of the flags read: the flag it names and the value
// written in it.
type flagWord struct {
	kind     flagKind
	value    string
	hasValue bool
}

// volumePattern is parse_additional_flags's pattern of a -v value; a value
// it does not match is skipped, and the options after the paths are dropped.
var volumePattern = regexp.MustCompile(`^(?P<host>[\w\s\\/:\-.]+?):(?P<container>[\w\s/\-.]+)(?::(ro|rw|z|Z))?`)

// dockerFlagsOf parses LAMBDA_DOCKER_FLAGS. A flag parse_additional_flags
// does not take, a word that is not a flag, or a value it cannot read is an
// error, which fails the container's start.
func dockerFlagsOf(s string) (*dockerFlags, error) {
	words, err := shellSplit(s)
	if err != nil {
		return nil, fmt.Errorf("LAMBDA_DOCKER_FLAGS: %w", err)
	}

	f := &dockerFlags{}

	var envFiles, composeFiles, envs []string

	for i := 0; i < len(words); i++ {
		w, wordErr := flagOf(words[i])
		if wordErr != nil {
			return nil, wordErr
		}

		if w.kind == flagPrivileged {
			if w.hasValue {
				return nil, fmt.Errorf("LAMBDA_DOCKER_FLAGS: --privileged takes no value: %q", words[i])
			}

			f.privileged = true

			continue
		}

		if !w.hasValue {
			if i+1 == len(words) || !isValue(words[i+1]) {
				return nil, fmt.Errorf("LAMBDA_DOCKER_FLAGS: %s expects one argument", words[i])
			}

			i++
			w.value = words[i]
		}

		switch w.kind {
		case flagEnv:
			envs = append(envs, w.value)
		case flagEnvFile:
			envFiles = append(envFiles, w.value)
		case flagComposeEnvFile:
			composeFiles = append(composeFiles, w.value)
		default:
			err = f.set(w.kind, w.value)
			if err != nil {
				return nil, fmt.Errorf("LAMBDA_DOCKER_FLAGS: %w", err)
			}
		}
	}

	err = f.readEnv(envFiles, composeFiles, envs)
	if err != nil {
		return nil, fmt.Errorf("LAMBDA_DOCKER_FLAGS: %w", err)
	}

	return f, nil
}

// negativeNumber is argparse's pattern of a word that, starting with -, is
// still a value.
var negativeNumber = regexp.MustCompile(`^-\d+$|^-\d*\.\d+$`)

// errAmbiguous is a long flag cut to a prefix more than one flag starts with.
var errAmbiguous = errors.New("ambiguous option")

// errPlatform is a --platform Docker refuses: an empty part, or more than
// os, arch and variant.
var errPlatform = errors.New("invalid platform")

// isValue is whether argparse takes word as a flag's value: a word that does
// not start with -, or is - alone, a negative number, or holds a blank
// without naming a flag. Any other word starting with - is read as a flag,
// and the flag before it is left without its value. argparse's own -h and
// --help name a flag too, and so does - before =, a prefix of every flag.
func isValue(word string) bool {
	if word == "" || word == "-" || !strings.HasPrefix(word, "-") {
		return true
	}

	_, err := flagOf(word)
	if err == nil || errors.Is(err, errAmbiguous) || namesHelp(word) || strings.HasPrefix(word, "-=") {
		return false
	}

	return negativeNumber.MatchString(word) || strings.Contains(word, " ")
}

// namesHelp is whether word names argparse's own help flag: -h with or
// without a value after it, or a prefix of --help before any =.
func namesHelp(word string) bool {
	if strings.HasPrefix(word, "-h") {
		return true
	}

	name, _, _ := strings.Cut(word, "=")

	const help = "--help"

	return len(name) > len("--") && len(name) <= len(help) && help[:len(name)] == name
}

// flagOf is the flag a word names and the value written in it, after = or
// right after a short flag's letter. A long flag may be cut to any prefix
// only it starts with, as argparse takes it.
func flagOf(word string) (flagWord, error) {
	unrecognized := fmt.Errorf("LAMBDA_DOCKER_FLAGS: unrecognized arguments: %s", word)

	if !strings.HasPrefix(word, "-") || word == "-" || word == "--" {
		return flagWord{}, unrecognized
	}

	if !strings.HasPrefix(word, "--") {
		short, rest := word[:2], word[2:]

		kind, ok := flagNames[short]
		if !ok {
			return flagWord{}, unrecognized
		}

		return flagWord{kind: kind, value: strings.TrimPrefix(rest, "="), hasValue: rest != ""}, nil
	}

	flag, value, hasValue := strings.Cut(word, "=")

	if kind, ok := flagNames[flag]; ok {
		return flagWord{kind: kind, value: value, hasValue: hasValue}, nil
	}

	var match flagKind

	for long, kind := range flagNames {
		if strings.HasPrefix(long, "--") && strings.HasPrefix(long, flag) {
			if match != 0 && match != kind {
				return flagWord{}, fmt.Errorf("LAMBDA_DOCKER_FLAGS: %w: %s", errAmbiguous, flag)
			}

			match = kind
		}
	}

	if match == 0 {
		return flagWord{}, unrecognized
	}

	return flagWord{kind: match, value: value, hasValue: hasValue}, nil
}

// set reads one flag's value into f.
func (f *dockerFlags) set(kind flagKind, value string) error {
	switch kind {
	case flagAddHost:
		parts := strings.Split(value, ":")
		if len(parts) < 2 { //nolint:mnd // host and address
			return fmt.Errorf("--add-host %q is not host:ip", value)
		}

		f.addHost(parts[0], parts[1])
	case flagLabel:
		key, v, _ := strings.Cut(value, "=")
		if key != "" {
			if f.labels == nil {
				f.labels = map[string]string{}
			}

			f.labels[key] = v
		}
	case flagNetwork:
		f.network = value
	case flagPlatform:
		// Docker reads the platform, os[/arch[/variant]], and refuses one
		// with an empty or a fourth part; an empty one is none.
		if value != "" {
			parts := strings.Split(value, "/")
			if len(parts) > 3 || slices.Contains(parts, "") {
				return fmt.Errorf("LAMBDA_DOCKER_FLAGS: --platform %q: %w", value, errPlatform)
			}

			parts = append(parts, "", "")
			f.platform = &container.Platform{OS: parts[0], Arch: parts[1], Variant: parts[2]}
		}
	case flagPublish:
		return f.publish(value)
	case flagUlimit:
		return f.ulimit(value)
	case flagUser:
		f.user = value
	case flagVolume:
		m := volumePattern.FindStringSubmatch(value)
		if m != nil {
			f.binds = append(f.binds, m[1]+":"+m[2])
		}
	case flagDNS:
		addr, err := netip.ParseAddr(value)
		if err != nil {
			return fmt.Errorf("--dns %q is not an address: %w", value, err)
		}

		f.dns = append(f.dns, addr)
	default:
	}

	return nil
}

// addHost adds an --add-host line; a later one of the same host replaces the
// earlier in its place, as parse_additional_flags keeps them in a dict.
func (f *dockerFlags) addHost(name, addr string) {
	line := name + ":" + addr

	for i, h := range f.extraHosts {
		if existing, _, _ := strings.Cut(h, ":"); existing == name {
			f.extraHosts[i] = line

			return
		}
	}

	f.extraHosts = append(f.extraHosts, line)
}

// publish reads a -p value: host:container or ip:host:container, the ip
// dropped, a host port or first-last range, and a container port with an
// optional /protocol.
func (f *dockerFlags) publish(value string) error {
	parts := strings.Split(value, ":")

	var hostPort, containerPort string

	switch len(parts) {
	case 2: //nolint:mnd // host:container
		hostPort, containerPort = parts[0], parts[1]
	case 3: //nolint:mnd // ip:host:container
		hostPort, containerPort = parts[1], parts[2]
	default:
		return fmt.Errorf("invalid port string provided: %s", value)
	}

	hostRange := strings.Split(hostPort, "-")
	if len(hostRange) > 2 { //nolint:mnd // first-last
		return fmt.Errorf("invalid port string provided: %s", value)
	}

	for _, p := range hostRange {
		_, err := strconv.ParseUint(p, 10, 16)
		if err != nil {
			return fmt.Errorf("invalid port string provided: %s", value)
		}
	}

	containerPort, protocol, _ := strings.Cut(containerPort, "/")
	if protocol == "" {
		protocol = "tcp"
	}

	n, err := strconv.ParseUint(containerPort, 10, 16)
	if err != nil {
		return fmt.Errorf("invalid port string provided: %s", value)
	}

	f.ports = append(f.ports, container.PortBinding{
		HostPort: hostPort, ContainerPort: uint16(n), Protocol: protocol,
	})

	return nil
}

// ulimit reads an --ulimit value, name=soft[:hard]; a later one of the same
// name replaces the earlier.
func (f *dockerFlags) ulimit(value string) error {
	name, limits, _ := strings.Cut(value, "=")
	softText, hardText, _ := strings.Cut(limits, ":")

	soft, err := strconv.ParseInt(softText, 10, 64)
	if err != nil {
		return fmt.Errorf("--ulimit %q: %w", value, err)
	}

	hard := soft

	if hardText != "" {
		hard, err = strconv.ParseInt(hardText, 10, 64)
		if err != nil {
			return fmt.Errorf("--ulimit %q: %w", value, err)
		}
	}

	u := container.Ulimit{Name: name, Soft: soft, Hard: hard}

	for i := range f.ulimits {
		if f.ulimits[i].Name == name {
			f.ulimits[i] = u

			return nil
		}
	}

	f.ulimits = append(f.ulimits, u)

	return nil
}

// readEnv sets f.env from the env files, then the compose env files, then
// each -e, a later one over an earlier, as parse_additional_flags does. A -e
// without = sets the variable empty.
func (f *dockerFlags) readEnv(envFiles, composeFiles, envs []string) error {
	if len(envFiles)+len(composeFiles)+len(envs) == 0 {
		return nil
	}

	f.env = map[string]string{}

	for _, path := range envFiles {
		lines, err := envLines(path)
		if err != nil {
			return err
		}

		// docker's format: a bare KEY takes gostack's own value of it, if
		// any.
		for _, line := range lines {
			key, value, found := strings.Cut(line, "=")
			if found {
				f.env[key] = value
			} else if v := os.Getenv(key); v != "" {
				f.env[key] = v
			}
		}
	}

	for _, path := range composeFiles {
		lines, err := envLines(path)
		if err != nil {
			return err
		}

		// compose's format: a line may start with export, a value may be
		// quoted and an unquoted one ends at " #"; a bare KEY is skipped.
		for _, line := range lines {
			key, value, found := strings.Cut(strings.TrimSpace(strings.TrimPrefix(line, "export ")), "=")
			if found {
				f.env[strings.TrimSpace(key)] = composeValue(strings.TrimSpace(value))
			}
		}
	}

	for _, e := range envs {
		key, value, _ := strings.Cut(e, "=")
		f.env[key] = value
	}

	return nil
}

// envLines is the lines of an env file, trimmed, without # comments and
// blank lines. gostack expands no variables in either format, where
// LocalStack's python-dotenv expands ${VAR} in a compose env file.
func envLines(path string) ([]string, error) {
	file, err := os.Open(path) //nolint:gosec // the path is the user's LAMBDA_DOCKER_FLAGS
	if err != nil {
		return nil, fmt.Errorf("read the env file: %w", err)
	}

	defer func() { _ = file.Close() }()

	var out []string

	lines := bufio.NewScanner(file)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}

	err = lines.Err()
	if err != nil {
		return nil, fmt.Errorf("read the env file: %w", err)
	}

	return out, nil
}

// composeValue is a compose env file's value without its quotes or, when
// unquoted, its trailing comment.
func composeValue(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}

	before, _, found := strings.Cut(v, " #")
	if found {
		return strings.TrimSpace(before)
	}

	return v
}

// shellSplit splits s into words as Python's shlex.split does: blanks
// separate words, single quotes keep everything, double quotes keep all but
// a backslash before " or \, and a backslash outside quotes keeps the next
// character.
func shellSplit(s string) ([]string, error) {
	var (
		words []string
		word  strings.Builder
		// inWord is a word begun, which an empty quoted word is too.
		inWord bool
	)

	for i := 0; i < len(s); i++ {
		c := s[i]

		switch c {
		case ' ', '\t', '\n', '\r':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		case '\\':
			if i+1 == len(s) {
				return nil, errors.New("no escaped character")
			}

			i++
			word.WriteByte(s[i])

			inWord = true
		case '\'', '"':
			end, err := quoted(s, i, &word)
			if err != nil {
				return nil, err
			}

			i = end
			inWord = true
		default:
			word.WriteByte(c)

			inWord = true
		}
	}

	if inWord {
		words = append(words, word.String())
	}

	return words, nil
}

// quoted writes the quoted text that starts at s[start] to word and returns
// the index of its closing quote.
func quoted(s string, start int, word *strings.Builder) (int, error) {
	q := s[start]

	for i := start + 1; i < len(s); i++ {
		c := s[i]

		switch {
		case c == q:
			return i, nil
		case q == '"' && c == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\'):
			i++
			word.WriteByte(s[i])
		default:
			word.WriteByte(c)
		}
	}

	return 0, errors.New("no closing quotation")
}
