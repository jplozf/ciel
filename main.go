package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chzyer/readline"
)

// majorVersion is the N of the "N.n-abcdef" version string; change it by hand.
const majorVersion = "0"

// Set at build time by the Makefile (go build -ldflags "-X main.name=value").
var (
	commitCount = "0"       // n: number of git commits
	commitHash  = "unknown" // abcdef: short hash of the last commit
)

func version() string {
	return fmt.Sprintf("%s.%s-%s", majorVersion, commitCount, commitHash)
}

// Config is the user configuration stored in ~/.ciel/config.json.
type Config struct {
	Compiler string   `json:"compiler"`
	Flags    []string `json:"flags"`
	Libs     []string `json:"libs"`
	Includes []string `json:"includes"`
	Timeout  int      `json:"timeout"` // maximum run time in seconds
}

// CielEnv holds the whole state of the REPL.
type CielEnv struct {
	BaseDir       string
	ConfigPath    string
	FunctionsPath string
	GlobalsPath   string
	HistoryPath   string
	Config        Config
	Functions     []string // persisted function definitions
	Globals       []string // persisted directives and type definitions
	Session       []string // statements replayed to keep variables alive (not persisted)
	DebugMode     bool
}

const (
	fnSeparator   = "\n// --- FN ---\n"
	declSeparator = "// --- DECL ---\n"
	beginMarker   = "\x01CIEL_BEGIN\x01"
	endMarker     = "\x01CIEL_END\x01"
	maxOutput     = 1 << 20 // 1 MiB
	defTimeout    = 5
)

var (
	fnRegex     = regexp.MustCompile(`^[a-zA-Z_][\w\s\*]*?[\s\*]([a-zA-Z_]\w*)\s*\([^;{}]*\)\s*\{`)
	headerRegex = regexp.MustCompile(`^[a-zA-Z_][\w\s\*]*?[\s\*]([a-zA-Z_]\w*)\s*\([^;{}]*\)$`)
	typeRegex   = regexp.MustCompile(`^(struct|union|enum)(\s+\w+)?\s*\{`)
	stmtRegex   = regexp.MustCompile(`^(printf|puts|putchar|for|while|do|if|switch|return)\b|^\{`)

	identRegex   = regexp.MustCompile(`^[a-zA-Z_]\w*$`)
	controlWords = map[string]bool{"if": true, "for": true, "while": true, "switch": true}

	cielCmds = []string{":help", ":version", ":list", ":ls", ":show ", ":edit ", ":del ", ":globals", ":delg ",
		":session", ":undo", ":reset", ":type ", ":lib ", ":include ", ":compiler ", ":timeout ",
		":export ", ":debug", ":save", ":clear", ":config", ":quit", ":exit"}
	cKeywords = []string{"int ", "double ", "float ", "char ", "void ", "long ", "unsigned ", "struct ",
		"typedef ", "#include <", "#define ", "printf(", "sizeof("}
)

const helpText = `Type C code directly: expressions print their value, variables stay alive.

  :list, :ls             list saved functions
  :show <name|n|all>     show a function
  :edit <name|n>         edit a function in $VISUAL / $EDITOR
  :del <name|n>          delete a function
  :globals               list directives and type definitions
  :delg <n>              delete a directive or type definition
  :session               show the statements of the current session
  :undo                  forget the last statement
  :reset                 forget all session variables
  :type <expr>           show the type of an expression
  :lib [rm] <name>       list, add or remove linked libraries
  :include [rm] <header> list, add or remove headers
  :compiler <name>       switch compiler (gcc, clang, tcc...)
  :timeout <seconds>     maximum run time of your code
  :export <file.c>       write everything to a standalone C file
  :debug [code]          toggle debug mode, or preview the generated code
  :save                  save functions and globals
  :clear                 erase everything (a .bak copy is kept)
  :config                show the configuration
  :version               show the CIEL version
  :quit, :q, :exit       leave CIEL

Note: variables are kept by replaying previous statements (their output is hidden),
so side effects such as writing files happen again. Use :undo or :reset if needed.
Functions cannot see session variables.`

func initEnv() (*CielEnv, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	base := filepath.Join(home, ".ciel")
	if err := os.MkdirAll(base, 0755); err != nil {
		return nil, err
	}

	env := &CielEnv{
		BaseDir:       base,
		ConfigPath:    filepath.Join(base, "config.json"),
		FunctionsPath: filepath.Join(base, "functions.c"),
		GlobalsPath:   filepath.Join(base, "globals.c"),
		HistoryPath:   filepath.Join(base, "history"),
	}

	data, err := os.ReadFile(env.ConfigPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		compiler := "gcc"
		if _, err := exec.LookPath("tcc"); err == nil {
			compiler = "tcc"
		}
		env.Config = Config{
			Compiler: compiler,
			Flags:    []string{"-std=c11"},
			Libs:     []string{"-lm"},
			Includes: []string{"stdio.h", "stdlib.h", "string.h", "math.h", "stdbool.h"},
		}
	case err != nil:
		return nil, err
	default:
		// Never overwrite a config file that we failed to parse.
		if err := json.Unmarshal(data, &env.Config); err != nil {
			return nil, fmt.Errorf("invalid %s: %w", env.ConfigPath, err)
		}
		var cleanFlags []string
		for _, f := range env.Config.Flags {
			if strings.HasPrefix(f, "-l") {
				env.Config.Libs = appendUnique(env.Config.Libs, f)
			} else {
				cleanFlags = append(cleanFlags, f)
			}
		}
		env.Config.Flags = cleanFlags
	}
	if env.Config.Timeout <= 0 {
		env.Config.Timeout = defTimeout
	}
	env.saveConfig()
	env.loadState()
	return env, nil
}

func appendUnique(slice []string, item string) []string {
	for _, s := range slice {
		if s == item {
			return slice
		}
	}
	return append(slice, item)
}

func (e *CielEnv) saveConfig() {
	data, err := json.MarshalIndent(e.Config, "", "  ")
	if err == nil {
		err = os.WriteFile(e.ConfigPath, data, 0644)
	}
	if err != nil {
		fmt.Printf("Error while saving config: %v\n", err)
	}
}

func (e *CielEnv) loadState() {
	if data, err := os.ReadFile(e.FunctionsPath); err == nil {
		for _, b := range strings.Split(strings.TrimSpace(string(data)), fnSeparator) {
			if strings.TrimSpace(b) != "" {
				e.Functions = append(e.Functions, b)
			}
		}
	}
	if data, err := os.ReadFile(e.GlobalsPath); err == nil {
		content := string(data)
		sep := declSeparator
		if !strings.Contains(content, declSeparator) {
			sep = "\n" // old format: one entry per line
		}
		for _, g := range strings.Split(content, sep) {
			if g = strings.TrimSpace(g); g != "" {
				e.Globals = append(e.Globals, g)
			}
		}
	}
}

func (e *CielEnv) saveState() error {
	fnContent := strings.Join(e.Functions, fnSeparator)
	if err := os.WriteFile(e.FunctionsPath, []byte(fnContent), 0644); err != nil {
		return err
	}
	var gl strings.Builder
	for _, g := range e.Globals {
		gl.WriteString(declSeparator + g + "\n")
	}
	return os.WriteFile(e.GlobalsPath, []byte(gl.String()), 0644)
}

func (e *CielEnv) persist() bool {
	if err := e.saveState(); err != nil {
		fmt.Printf("Error while saving: %v\n", err)
		return false
	}
	return true
}

// scrub blanks out comments and the contents of string/char literals, keeping
// the length unchanged. It also reports whether a block comment is still open.
func scrub(s string) (string, bool) {
	b := []byte(s)
	for i := 0; i < len(b); i++ {
		switch {
		case b[i] == '"' || b[i] == '\'':
			q := b[i]
			for i++; i < len(b) && b[i] != q && b[i] != '\n'; i++ {
				if b[i] == '\\' && i+1 < len(b) {
					b[i] = ' '
					i++
				}
				b[i] = ' '
			}
		case b[i] == '/' && i+1 < len(b) && b[i+1] == '/':
			for ; i < len(b) && b[i] != '\n'; i++ {
				b[i] = ' '
			}
		case b[i] == '/' && i+1 < len(b) && b[i+1] == '*':
			end := strings.Index(s[i+2:], "*/")
			stop := len(b)
			if end >= 0 {
				stop = i + 2 + end + 2
			}
			for ; i < stop; i++ {
				if b[i] != '\n' {
					b[i] = ' '
				}
			}
			if end < 0 {
				return string(b), true
			}
			i--
		}
	}
	return string(b), false
}

// isComplete tells whether the input can be evaluated or needs more lines.
func isComplete(code string) bool {
	clean, openComment := scrub(code)
	clean = strings.TrimSpace(clean)
	if openComment || strings.HasSuffix(clean, "\\") {
		return false
	}
	depth := 0
	for _, ch := range clean {
		switch ch {
		case '{', '(', '[':
			depth++
		case '}', ')', ']':
			depth--
		}
	}
	if depth > 0 {
		return false
	}
	// A function header whose "{" comes on the next line.
	m := headerRegex.FindStringSubmatch(clean)
	return m == nil || controlWords[m[1]]
}

func extractFnName(code string) string {
	clean, _ := scrub(code)
	m := fnRegex.FindStringSubmatch(strings.TrimSpace(clean))
	if m == nil || controlWords[m[1]] {
		return ""
	}
	return m[1]
}

// isTypeDefinition reports whether code (already scrubbed) only defines a type.
// "struct {int a;} p;" declares a variable, so it belongs to the session.
func isTypeDefinition(code string) bool {
	if strings.HasPrefix(code, "typedef") {
		return true
	}
	if !typeRegex.MatchString(code) {
		return false
	}
	depth := 0
	for i, ch := range code {
		switch ch {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				rest := strings.TrimSpace(code[i+1:])
				return rest == "" || rest == ";"
			}
		}
	}
	return false
}

// prototype returns the forward declaration of a function definition.
func prototype(fn string) string {
	clean, _ := scrub(fn)
	i := strings.Index(clean, "{")
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(clean[:i]) + ";"
}

func (e *CielEnv) getFunctionNames(withParen bool) []string {
	var names []string
	for _, fn := range e.Functions {
		if name := extractFnName(fn); name != "" {
			if withParen {
				name += "("
			}
			names = append(names, name)
		}
	}
	return names
}

func (e *CielEnv) resolveFunction(target string) (int, error) {
	target = strings.TrimSpace(target)
	if idx, err := strconv.Atoi(target); err == nil {
		if idx >= 1 && idx <= len(e.Functions) {
			return idx - 1, nil
		}
		return -1, fmt.Errorf("index out of range (1..%d)", len(e.Functions))
	}
	for i, fn := range e.Functions {
		if extractFnName(fn) == target {
			return i, nil
		}
	}
	return -1, fmt.Errorf("function %q not found", target)
}

func (e *CielEnv) printDebugSource(src string) {
	cmdPreview := fmt.Sprintf("%s %s eval.c -o eval %s",
		e.Config.Compiler,
		strings.Join(e.Config.Flags, " "),
		strings.Join(e.Config.Libs, " "))

	fmt.Printf("\033[1;33m--- [DEBUG] Command: %s ---\033[0m\n", strings.TrimSpace(cmdPreview))
	for i, line := range strings.Split(strings.TrimRight(src, "\n"), "\n") {
		fmt.Printf("\033[90m%3d |\033[0m %s\n", i+1, line)
	}
	fmt.Println("\033[1;33m---------------------------------------------\033[0m")
}

type dynamicCompleter struct {
	env *CielEnv
}

func (c *dynamicCompleter) Do(line []rune, pos int) ([][]rune, int) {
	lineStr := string(line[:pos])

	var candidates []string
	var prefix string
	for _, cmd := range []string{":show ", ":edit ", ":del "} {
		if strings.HasPrefix(lineStr, cmd) {
			prefix = strings.TrimPrefix(lineStr, cmd)
			candidates = c.env.getFunctionNames(false)
		}
	}
	if candidates == nil {
		prefix = lineStr[strings.LastIndexAny(lineStr, " \t(+-*/=;,")+1:]
		if prefix == "" {
			return nil, 0
		}
		if strings.HasPrefix(prefix, ":") {
			candidates = cielCmds
		} else {
			candidates = append(c.env.getFunctionNames(true), cKeywords...)
		}
	}

	var matches [][]rune
	for _, cand := range candidates {
		if strings.HasPrefix(cand, prefix) {
			matches = append(matches, []rune(cand[len(prefix):]))
		}
	}
	return matches, len([]rune(prefix))
}

func formatIncludeDirective(inc string) string {
	inc = strings.TrimSpace(inc)
	if strings.HasPrefix(inc, "<") || strings.HasPrefix(inc, "\"") {
		return "#include " + inc
	}
	return fmt.Sprintf("#include <%s>", inc)
}

const printMacro = `#define _CIEL_PRINT(x) _Generic((x), \
    _Bool: printf("=> %s\n", (x) ? "true" : "false"), \
    char: printf("=> '%c'\n", (x)), \
    signed char: printf("=> %d\n", (x)), \
    unsigned char: printf("=> %u\n", (x)), \
    short: printf("=> %d\n", (x)), \
    unsigned short: printf("=> %u\n", (x)), \
    int: printf("=> %d\n", (x)), \
    unsigned int: printf("=> %u\n", (x)), \
    long: printf("=> %ld\n", (x)), \
    unsigned long: printf("=> %lu\n", (x)), \
    long long: printf("=> %lld\n", (x)), \
    unsigned long long: printf("=> %llu\n", (x)), \
    float: printf("=> %g\n", (x)), \
    double: printf("=> %.15g\n", (x)), \
    long double: printf("=> %Lg\n", (x)), \
    char*: printf("=> \"%s\"\n", (x)), \
    const char*: printf("=> \"%s\"\n", (x)), \
    void*: printf("=> %p\n", (x)), \
    default: printf("=> [unprintable value]\n") \
)
`

// program describes one C file to generate.
type program struct {
	funcs   []string
	globals []string
	session []string
	stmt    string // new statement or expression
	print   bool   // print the value of stmt
}

func (e *CielEnv) current() program {
	return program{funcs: e.Functions, globals: e.Globals, session: e.Session}
}

func (e *CielEnv) buildSource(p program) string {
	var sb strings.Builder
	// Headers such as shell.h use these to know when statements are replayed.
	sb.WriteString("#define _DEFAULT_SOURCE 1\n#define CIEL_REPL 1\n")
	sb.WriteString("static int ciel_replaying = 1;\n")
	for _, inc := range e.Config.Includes {
		sb.WriteString(formatIncludeDirective(inc) + "\n")
	}
	sb.WriteString("\n")
	if p.print {
		sb.WriteString(printMacro)
	}
	for _, g := range p.globals {
		sb.WriteString(g + "\n")
	}
	sb.WriteString("\n")
	// Prototypes let functions call each other regardless of their order.
	for _, f := range p.funcs {
		sb.WriteString(prototype(f) + "\n")
	}
	sb.WriteString("\n")
	for _, f := range p.funcs {
		sb.WriteString(f + "\n\n")
	}

	sb.WriteString("int main(void) {\n")
	sb.WriteString("    setvbuf(stdout, NULL, _IONBF, 0);\n")
	for _, s := range p.session {
		sb.WriteString("    " + s + "\n")
	}
	sb.WriteString("    ciel_replaying = 0;\n")
	// Everything printed before this marker comes from the replay and is hidden.
	sb.WriteString(`    fputs("\001CIEL_BEGIN\001", stdout);` + "\n")
	if p.stmt != "" {
		if p.print {
			fmt.Fprintf(&sb, "    _CIEL_PRINT((%s));\n", p.stmt)
		} else {
			sb.WriteString("    " + p.stmt + "\n")
		}
	}
	sb.WriteString(`    fputs("\001CIEL_END\001", stdout);` + "\n")
	sb.WriteString("    return 0;\n}\n")
	return sb.String()
}

// capture keeps only what follows beginMarker, with a size limit.
type capture struct {
	buf     bytes.Buffer
	begun   bool
	clipped bool
}

func (c *capture) Write(p []byte) (int, error) {
	n := len(p)
	c.buf.Write(p)
	if !c.begun {
		if i := bytes.Index(c.buf.Bytes(), []byte(beginMarker)); i >= 0 {
			c.buf.Next(i + len(beginMarker))
			c.begun = true
		} else if extra := c.buf.Len() - len(beginMarker); extra > 0 {
			c.buf.Next(extra)
		}
	}
	if c.buf.Len() > maxOutput {
		c.buf.Truncate(maxOutput)
		c.clipped = true
	}
	return n, nil
}

type result struct {
	output    string
	completed bool // the end of main was reached
}

// compile builds the source in a temporary directory and optionally runs it.
// compileErr is set if compilation failed, runErr if the program failed.
func (e *CielEnv) compile(source string, run bool) (res result, compileErr, runErr error) {
	tmpDir, err := os.MkdirTemp("", "ciel-*")
	if err != nil {
		return res, err, nil
	}
	defer os.RemoveAll(tmpDir)

	srcFile := filepath.Join(tmpDir, "eval.c")
	binFile := filepath.Join(tmpDir, "eval")
	if err := os.WriteFile(srcFile, []byte(source), 0600); err != nil {
		return res, err, nil
	}

	args := append([]string{}, e.Config.Flags...)
	args = append(args, srcFile, "-o", binFile)
	args = append(args, e.Config.Libs...)

	if e.DebugMode {
		e.printDebugSource(source)
	}

	if out, err := exec.Command(e.Config.Compiler, args...).CombinedOutput(); err != nil {
		msg := strings.ReplaceAll(string(out), tmpDir+string(os.PathSeparator), "")
		if msg == "" {
			msg = err.Error() + "\n" // e.g. compiler not found
		}
		return res, errors.New(msg), nil
	}
	if !run {
		return res, nil, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(e.Config.Timeout)*time.Second)
	defer cancel()
	out := &capture{}
	cmd := exec.CommandContext(ctx, binFile)
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.WaitDelay = time.Second
	// cd() in shell.h writes the new directory to this file.
	cwdFile := filepath.Join(tmpDir, "cwd")
	cmd.Env = append(os.Environ(), "CIEL_CWD_FILE="+cwdFile)
	runErr = cmd.Run()
	if dir, err := os.ReadFile(cwdFile); err == nil {
		if err := os.Chdir(string(dir)); err != nil {
			fmt.Printf("cd: %v\n", err)
		}
	}

	if out.begun {
		res.output = out.buf.String()
	}
	if i := strings.Index(res.output, endMarker); i >= 0 {
		res.output = res.output[:i] + res.output[i+len(endMarker):]
		res.completed = true
	}
	if out.clipped {
		res.output += "\n[output truncated]"
	}
	if ctx.Err() == context.DeadlineExceeded {
		runErr = fmt.Errorf("timed out after %d s (see :timeout)", e.Config.Timeout)
	}
	return res, nil, runErr
}

// check compiles a program without running it.
func (e *CielEnv) check(p program) error {
	_, compileErr, _ := e.compile(e.buildSource(p), false)
	return compileErr
}

// eval handles a complete piece of C input.
func (e *CielEnv) eval(code string) {
	clean, _ := scrub(code)
	clean = strings.TrimSpace(clean)

	switch {
	case strings.HasPrefix(clean, "#"):
		e.addGlobal(code, "Directive added.")
	case extractFnName(code) != "":
		e.addFunction(code)
	case isTypeDefinition(clean):
		if !strings.HasSuffix(clean, ";") {
			code += ";"
		}
		e.addGlobal(code, "Type definition added.")
	default:
		e.runStatement(code)
	}
}

func (e *CielEnv) addGlobal(code, success string) {
	p := e.current()
	p.globals = append(append([]string{}, e.Globals...), code)
	if err := e.check(p); err != nil {
		fmt.Printf("Error:\n%v", err)
		return
	}
	e.Globals = p.globals
	if e.persist() {
		fmt.Println(success)
	}
}

// addFunction adds a function, or replaces the one with the same name.
func (e *CielEnv) addFunction(code string) {
	name := extractFnName(code)
	funcs := append([]string{}, e.Functions...)
	verb := "saved"
	if i, err := e.resolveFunction(name); err == nil {
		funcs[i] = code
		verb = "replaced"
	} else {
		funcs = append(funcs, code)
	}
	p := e.current()
	p.funcs = funcs
	if err := e.check(p); err != nil {
		fmt.Printf("Compilation error:\n%v", err)
		return
	}
	e.Functions = funcs
	if e.persist() {
		fmt.Printf("Function %q %s in ~/.ciel/functions.c\n", name, verb)
	}
}

func (e *CielEnv) runStatement(code string) {
	clean, _ := scrub(code)
	clean = strings.TrimSpace(clean)
	bare := strings.TrimSuffix(clean, ";")
	// scrub keeps lengths, so this removes a final ";" even before a comment.
	stmt := strings.TrimSpace(code)

	p := e.current()
	var res result
	var compileErr, runErr error
	isExpr := !stmtRegex.MatchString(clean) && !strings.Contains(bare, ";")

	if isExpr {
		expr := stmt
		scrubbed, _ := scrub(stmt)
		if i := strings.LastIndex(scrubbed, ";"); i >= 0 && strings.TrimSpace(scrubbed[i+1:]) == "" {
			expr = stmt[:i]
		} else if i := strings.Index(stmt, "//"); i >= 0 && strings.TrimSpace(scrubbed[i:]) == "" {
			expr = stmt[:i]
		}
		p.stmt, p.print = strings.TrimSpace(expr), true
		res, compileErr, runErr = e.compile(e.buildSource(p), true)
		stmt = fmt.Sprintf("(void)(%s);", p.stmt)
	}
	if !isExpr || compileErr != nil {
		// Not a printable expression: run it as a plain statement.
		stmt = strings.TrimSpace(code)
		if !strings.HasSuffix(clean, ";") && !strings.HasSuffix(clean, "}") {
			if strings.Contains(stmt, "//") {
				stmt += "\n" // do not put ";" inside a comment
			}
			stmt += ";"
		}
		p.stmt, p.print = stmt, false
		res, compileErr, runErr = e.compile(e.buildSource(p), true)
	}

	if compileErr != nil {
		fmt.Printf("Error:\n%v", compileErr)
		if len(e.Session) > 0 && e.check(e.current()) != nil {
			fmt.Println("The session itself no longer compiles. Use :undo or :reset.")
		}
		return
	}

	if isExpr && !p.print && runErr == nil && identRegex.MatchString(bare) {
		fmt.Println("=> [unprintable value]")
	}
	if res.output != "" {
		fmt.Print(res.output)
		if !strings.HasSuffix(res.output, "\n") {
			fmt.Println()
		}
	}
	switch {
	case runErr != nil:
		fmt.Printf("Program failed: %v (statement not kept)\n", runErr)
	case !res.completed:
		fmt.Println("Program exited early (statement not kept).")
	default:
		e.Session = append(e.Session, stmt)
	}
}

func getEditor() string {
	for _, envVar := range []string{"VISUAL", "EDITOR"} {
		if ed := strings.TrimSpace(os.Getenv(envVar)); ed != "" {
			return ed
		}
	}
	if _, err := exec.LookPath("nano"); err == nil {
		return "nano"
	}
	return "vi"
}

func (e *CielEnv) editFunction(idx int) {
	original := e.Functions[idx]
	tmpFile, err := os.CreateTemp("", fmt.Sprintf("ciel-%s-*.c", extractFnName(original)))
	if err != nil {
		fmt.Printf("Error creating temporary file: %v\n", err)
		return
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	_, err = tmpFile.WriteString(original + "\n")
	tmpFile.Close()
	if err != nil {
		fmt.Printf("Error writing temporary file: %v\n", err)
		return
	}

	editor := getEditor()
	parts := strings.Fields(editor) // supports values such as "code -w"
	cmd := exec.Command(parts[0], append(parts[1:], tmpPath)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Printf("Editor error (%s): %v\n", editor, err)
		return
	}

	data, err := os.ReadFile(tmpPath)
	if err != nil {
		fmt.Printf("Error reading edited file: %v\n", err)
		return
	}
	edited := strings.TrimSpace(string(data))
	switch {
	case edited == "":
		fmt.Println("Edit cancelled (empty file).")
		return
	case edited == strings.TrimSpace(original):
		fmt.Println("No changes detected.")
		return
	case extractFnName(edited) == "" || !isComplete(edited):
		fmt.Println("Error: the edited code is not a valid C function definition.")
		return
	}

	p := e.current()
	p.funcs = append([]string{}, e.Functions...)
	p.funcs[idx] = edited
	if err := e.check(p); err != nil {
		fmt.Printf("Compilation failed (previous version kept):\n%v", err)
		return
	}
	e.Functions = p.funcs
	if e.persist() {
		fmt.Printf("Function %q updated in ~/.ciel/functions.c\n", extractFnName(edited))
	}
}

func (e *CielEnv) handleLib(args []string) {
	if len(args) == 0 {
		fmt.Printf("Linked libraries: %v\n", e.Config.Libs)
		fmt.Println("Usage: :lib -lpthread   or   :lib rm -lpthread")
		return
	}
	flag := func(s string) string {
		if !strings.HasPrefix(s, "-") {
			return "-l" + s
		}
		return s
	}
	if args[0] == "rm" && len(args) >= 2 {
		target := flag(args[1])
		var updated []string
		for _, l := range e.Config.Libs {
			if l != target {
				updated = append(updated, l)
			}
		}
		e.Config.Libs = updated
		e.saveConfig()
		fmt.Printf("Library %s removed. Current: %v\n", target, e.Config.Libs)
		return
	}
	for _, raw := range args {
		lib := flag(raw)
		old := append([]string{}, e.Config.Libs...)
		e.Config.Libs = appendUnique(e.Config.Libs, lib)
		if err := e.check(e.current()); err != nil {
			e.Config.Libs = old
			fmt.Printf("Failed to link with %s:\n%v", lib, err)
			continue
		}
		e.saveConfig()
		fmt.Printf("Library added: %s (config.json updated)\n", lib)
	}
}

func (e *CielEnv) handleInclude(arg string) {
	if arg == "" {
		fmt.Printf("Active includes: %v\n", e.Config.Includes)
		fmt.Println(`Usage: :include <time.h>   or   :include "my_file.h"   or   :include rm time.h`)
		return
	}
	old := append([]string{}, e.Config.Includes...)
	if target, ok := strings.CutPrefix(arg, "rm "); ok {
		target = strings.Trim(strings.TrimSpace(target), "<>\"")
		var updated []string
		for _, inc := range old {
			if strings.Trim(inc, "<>\"") != target {
				updated = append(updated, inc)
			}
		}
		e.Config.Includes = updated
		if err := e.check(e.current()); err != nil {
			e.Config.Includes = old
			fmt.Printf("Cannot remove %s, your code needs it:\n%v", target, err)
			return
		}
		e.saveConfig()
		fmt.Printf("Header %s removed. Current: %v\n", target, e.Config.Includes)
		return
	}

	stored := arg
	if strings.HasPrefix(arg, "<") && strings.HasSuffix(arg, ">") {
		stored = strings.Trim(arg, "<>")
	}
	e.Config.Includes = appendUnique(e.Config.Includes, stored)
	if err := e.check(e.current()); err != nil {
		e.Config.Includes = old
		fmt.Printf("Cannot include %s:\n%v", arg, err)
		return
	}
	e.saveConfig()
	fmt.Printf("Header added: %s (config.json updated)\n", formatIncludeDirective(stored))
}

// showType prints the type of an expression without evaluating it.
func (e *CielEnv) showType(expr string) {
	types := []string{"_Bool", "char", "signed char", "unsigned char", "short", "unsigned short",
		"int", "unsigned int", "long", "unsigned long", "long long", "unsigned long long",
		"float", "double", "long double", "char *", "const char *", "void *",
		"int *", "const int *", "double *", "float *"}
	var assoc []string
	for _, t := range types {
		assoc = append(assoc, fmt.Sprintf(`%s: "%s"`, t, t))
	}
	p := e.current()
	p.stmt = fmt.Sprintf(`printf("%%s (%%zu bytes)\n", _Generic((%s), %s, default: "other type"), sizeof(%s));`,
		expr, strings.Join(assoc, ", "), expr)
	res, compileErr, runErr := e.compile(e.buildSource(p), true)
	switch {
	case compileErr != nil:
		fmt.Printf("Error:\n%v", compileErr)
	case runErr != nil:
		fmt.Printf("Program failed: %v\n", runErr)
	default:
		fmt.Print(res.output)
	}
}

// dropBrokenSession resets the session if it no longer compiles.
func (e *CielEnv) dropBrokenSession() {
	if len(e.Session) > 0 && e.check(e.current()) != nil {
		e.Session = nil
		fmt.Println("Session variables cleared (they depended on it).")
	}
}

// handleCommand runs a ":" command and returns true when CIEL must quit.
func (e *CielEnv) handleCommand(trimmed string) bool {
	fields := strings.Fields(trimmed)
	cmd, args := fields[0], fields[1:]
	arg := strings.TrimSpace(strings.TrimPrefix(trimmed, cmd))

	// need prints the usage line when the argument is missing.
	need := func(usage string) bool {
		if arg == "" {
			fmt.Println("Usage: " + usage)
		}
		return arg != ""
	}

	switch cmd {
	case ":quit", ":q", ":exit":
		return true

	case ":version":
		fmt.Println("CIEL " + version())

	case ":help", ":h":
		fmt.Println(helpText)

	case ":list", ":ls":
		if len(e.Functions) == 0 {
			fmt.Println("(no saved functions)")
		}
		for i, f := range e.Functions {
			fmt.Printf("[%d] %s\n", i+1, strings.TrimSuffix(prototype(f), ";"))
		}

	case ":show":
		if !need(":show <function_name|index|all>") {
			return false
		}
		if arg == "all" {
			if len(e.Functions) == 0 {
				fmt.Println("(no saved functions)")
			}
			for i, f := range e.Functions {
				fmt.Printf("--- [%d] %s ---\n%s\n\n", i+1, extractFnName(f), f)
			}
			return false
		}
		idx, err := e.resolveFunction(arg)
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			return false
		}
		for n, l := range strings.Split(e.Functions[idx], "\n") {
			fmt.Printf("%3d | %s\n", n+1, l)
		}

	case ":edit", ":del", ":rm":
		if !need(cmd + " <function_name|index>") {
			return false
		}
		idx, err := e.resolveFunction(arg)
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			return false
		}
		if cmd == ":edit" {
			e.editFunction(idx)
			return false
		}
		p := e.current()
		p.funcs = append(append([]string{}, e.Functions[:idx]...), e.Functions[idx+1:]...)
		p.session = nil
		if err := e.check(p); err != nil {
			fmt.Printf("Cannot delete, other code depends on it:\n%v", err)
			return false
		}
		name := extractFnName(e.Functions[idx])
		e.Functions = p.funcs
		if e.persist() {
			fmt.Printf("Function [%d] %q deleted.\n", idx+1, name)
			e.dropBrokenSession()
		}

	case ":globals":
		if len(e.Globals) == 0 {
			fmt.Println("(no directives or type definitions)")
		}
		for i, g := range e.Globals {
			fmt.Printf("[%d] %s\n", i+1, g)
		}

	case ":delg":
		n, err := strconv.Atoi(arg)
		if err != nil || n < 1 || n > len(e.Globals) {
			fmt.Println("Usage: :delg <index>   (see :globals)")
			return false
		}
		p := e.current()
		p.globals = append(append([]string{}, e.Globals[:n-1]...), e.Globals[n:]...)
		p.session = nil
		if err := e.check(p); err != nil {
			fmt.Printf("Cannot delete, other code depends on it:\n%v", err)
			return false
		}
		e.Globals = p.globals
		if e.persist() {
			fmt.Println("Deleted.")
			e.dropBrokenSession()
		}

	case ":session":
		if len(e.Session) == 0 {
			fmt.Println("(empty session)")
		}
		for i, s := range e.Session {
			fmt.Printf("%3d | %s\n", i+1, s)
		}

	case ":undo":
		if len(e.Session) == 0 {
			fmt.Println("Nothing to undo.")
			return false
		}
		fmt.Printf("Forgotten: %s\n", e.Session[len(e.Session)-1])
		e.Session = e.Session[:len(e.Session)-1]

	case ":reset":
		e.Session = nil
		fmt.Println("Session variables cleared.")

	case ":type":
		if need(":type <expression>") {
			e.showType(arg)
		}

	case ":lib":
		e.handleLib(args)

	case ":include":
		e.handleInclude(arg)

	case ":compiler":
		if !need(":compiler <gcc|clang|tcc>") {
			return false
		}
		old := e.Config.Compiler
		e.Config.Compiler = arg
		if err := e.check(e.current()); err != nil {
			e.Config.Compiler = old
			fmt.Printf("Cannot use %s:\n%v", arg, err)
			return false
		}
		e.saveConfig()
		fmt.Printf("Compiler set to %s\n", arg)

	case ":timeout":
		n, err := strconv.Atoi(arg)
		if err != nil || n < 1 {
			fmt.Println("Usage: :timeout <seconds>")
			return false
		}
		e.Config.Timeout = n
		e.saveConfig()
		fmt.Printf("Timeout set to %d s\n", n)

	case ":export":
		if !need(":export <file.c>") {
			return false
		}
		var src []string
		for _, l := range strings.Split(e.buildSource(e.current()), "\n") {
			if !strings.Contains(l, `\001CIEL_`) {
				// Outside the REPL the statements run for real.
				l = strings.Replace(l, "ciel_replaying = 1;", "ciel_replaying = 0;", 1)
				src = append(src, l)
			}
		}
		// O_EXCL: never overwrite an existing file.
		f, err := os.OpenFile(arg, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err == nil {
			_, err = f.WriteString(strings.Join(src, "\n"))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil {
			fmt.Printf("Export error: %v\n", err)
		} else {
			fmt.Printf("Exported to %s\n", arg)
		}

	case ":debug":
		if arg == "" {
			e.DebugMode = !e.DebugMode
			if e.DebugMode {
				fmt.Println("Debug mode ON (generated C code is shown before each compilation).")
			} else {
				fmt.Println("Debug mode OFF.")
			}
			return false
		}
		// One-off preview of a directive, function or statement.
		p := e.current()
		switch {
		case strings.HasPrefix(arg, "#"):
			p.globals = append(append([]string{}, p.globals...), arg)
		case extractFnName(arg) != "":
			p.funcs = append(append([]string{}, p.funcs...), arg)
		default:
			p.stmt = arg
			p.print = !stmtRegex.MatchString(arg) && !strings.Contains(arg, ";")
		}
		e.printDebugSource(e.buildSource(p))

	case ":save":
		if e.persist() {
			fmt.Println("Environment saved in ~/.ciel")
		}

	case ":clear":
		for _, path := range []string{e.FunctionsPath, e.GlobalsPath} {
			data, err := os.ReadFile(path)
			if err == nil && len(data) > 0 {
				err = os.WriteFile(path+".bak", data, 0644)
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				fmt.Printf("Backup failed, nothing cleared: %v\n", err)
				return false
			}
		}
		e.Functions, e.Globals, e.Session = nil, nil, nil
		if e.persist() {
			fmt.Println("Environment reset (backups: ~/.ciel/*.bak).")
		}

	case ":config":
		fmt.Printf("Compiler : %s\nFlags    : %v\nLibs     : %v\nIncludes : %v\nTimeout  : %d s\n",
			e.Config.Compiler, e.Config.Flags, e.Config.Libs, e.Config.Includes, e.Config.Timeout)

	default:
		fmt.Printf("Unknown command: %s (try :help)\n", cmd)
	}
	return false
}

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "--version" || os.Args[1] == "-v") {
		fmt.Println("CIEL " + version())
		return
	}

	env, err := initEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialise ~/.ciel: %v\n", err)
		os.Exit(1)
	}

	rl, err := readline.NewEx(&readline.Config{
		Prompt:          "\033[1;36mciel>\033[0m ",
		HistoryFile:     env.HistoryPath,
		HistoryLimit:    1000,
		AutoComplete:    &dynamicCompleter{env: env},
		InterruptPrompt: "^C",
		EOFPrompt:       "exit",
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialise readline: %v\n", err)
		os.Exit(1)
	}
	defer rl.Close()

	// Ctrl+C while a program runs must stop that program, not CIEL.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	go func() {
		for range interrupts {
		}
	}()

	fmt.Printf("CIEL %s — C Interactive Environment Loop (compiler: %s)\n", version(), env.Config.Compiler)
	fmt.Printf("Storage: %s (%d function(s) loaded)\n", env.BaseDir, len(env.Functions))
	fmt.Println("Type :help for the list of commands, :quit to leave.")

	var buffer strings.Builder
	for {
		if buffer.Len() == 0 {
			rl.SetPrompt("\033[1;36mciel>\033[0m ")
		} else {
			rl.SetPrompt("\033[36m ...>\033[0m ")
		}

		line, err := rl.Readline()
		if err == readline.ErrInterrupt {
			if buffer.Len() > 0 {
				buffer.Reset()
				fmt.Println("(input cancelled)")
				continue
			}
			break
		} else if err != nil {
			if err != io.EOF {
				fmt.Printf("Input error: %v\n", err)
			}
			break
		}

		trimmed := strings.TrimSpace(line)
		if buffer.Len() == 0 {
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, ":") {
				if env.handleCommand(trimmed) {
					return
				}
				continue
			}
		}

		buffer.WriteString(line + "\n")
		code := strings.TrimSpace(buffer.String())
		if !isComplete(code) {
			continue
		}
		buffer.Reset()
		env.eval(code)
	}
}
