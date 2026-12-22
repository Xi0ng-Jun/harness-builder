package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"harness-builder/internal/worker"
)

var defaultArgs = []string{"{prompt}", "{input}", "{output}"}
var modelName = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z_0-9]*)?_(URL|KEY|TOKEN|MODEL|MODEL_NAME)$`)

func (p *Project) ProgramArgs() []string {
	if p.Agent.Args == nil {
		return defaultArgs
	}
	return p.Agent.Args
}

func (p *Project) programOptions() error {
	a := p.Agent
	if a.Runtime == "@portable" || p.SolverProduct() != "" {
		if len(a.Editable) != 1 || strings.HasSuffix(a.Editable[0], "/") || a.Args != nil || len(a.Env)+len(a.Files) != 0 {
			return errors.New("An installed product accepts one editable prompt, not Python arguments, files or env.")
		}
		return nil
	}
	args, fields := p.ProgramArgs(), slices.Clone(defaultArgs)
	for i, alternative := range []string{"{harness}", "{stdin}", "{stdout}"} {
		if slices.Contains(args, alternative) {
			fields[i] = alternative
		}
	}
	if fields[0] != "{harness}" && (len(a.Editable) != 1 || strings.HasSuffix(a.Editable[0], "/")) {
		return errors.New("Use {harness} in agent.args for multiple editable paths or directories.")
	}
	bad := errors.New("ARGUMENTS_REQUIRED: include these placeholder arguments: " + strings.Join(fields, ", "))
	for _, f := range fields {
		if !slices.Contains(args, f) {
			return bad
		}
	}
	for _, arg := range args {
		if strings.TrimSpace(arg) == "" || strings.Contains(arg, "{") && !slices.Contains(fields, arg) {
			return bad
		}
	}
	seen := map[string]bool{}
	for key, value := range a.Env {
		name, _ := value.(string)
		if (key != "url" && key != "key" && key != "model") || !modelName.MatchString(name) || seen[name] {
			return errors.New("Use distinct model variable names, never values.")
		}
		seen[name] = true
	}
	for _, name := range a.Files {
		rel, err := filepath.Rel(filepath.Dir(a.Runtime), name)
		first, _, _ := strings.Cut(rel, "/")
		if err != nil || !filepath.IsLocal(rel) || rel == "." || first == "program.py" || first == "run" {
			return errors.New("agent.files must be beside the program and not replace the fixed entry.")
		}
	}
	return nil
}

// Ask the selected language runtime for syntax facts only. No import of the
// entry, project search path, site startup, inherited credentials or defaults.
const syntaxFacts = `import ast,json,sys
source=sys.stdin.buffer.read()
if not source.strip(): sys.exit(1)
tree=ast.parse(source)
names,modules,required,arguments=set(),set(),[],[]
def literal(x):
    return x.value if isinstance(x,ast.Constant) and isinstance(x.value,str) else ''
def environ(x):
    return isinstance(x,ast.Attribute) and x.attr=='environ' and isinstance(x.value,ast.Name) and x.value.id=='os'
for n in ast.walk(tree):
    if isinstance(n,ast.Import): modules.update(a.name.split('.')[0] for a in n.names)
    if isinstance(n,ast.ImportFrom) and n.module: modules.add(n.module.split('.')[0])
    if isinstance(n,ast.Subscript) and environ(n.value): names.add(literal(n.slice))
    if not isinstance(n,ast.Call) or not isinstance(n.func,ast.Attribute): continue
    f=n.func
    if n.args and ((f.attr=='get' and environ(f.value)) or (f.attr=='getenv' and isinstance(f.value,ast.Name) and f.value.id=='os')):
        names.add(literal(n.args[0]))
    if f.attr!='add_argument': continue
    arguments.extend(literal(a) for a in n.args if literal(a).lstrip('-').replace('-','_').isidentifier())
    if any(k.arg=='required' and isinstance(k.value,ast.Constant) and k.value.value is True for k in n.keywords):
        flags=[literal(a) for a in n.args if literal(a).startswith('-')]
        if flags: required.append(flags)
print(json.dumps(dict(names=sorted(names),modules=sorted(modules),required=required,arguments=arguments)))`

type facts struct {
	Arguments      []string
	Names, Modules []string
	Required       [][]string
}

func inspectProgram(root, entry string) (facts, worker.Python, error) {
	var info facts
	py, err := worker.ProjectPython()
	if err != nil {
		return info, py, err
	}
	if _, explicit := os.LookupEnv("HB_PROJECT_PYTHON"); !explicit && (strings.HasPrefix(py.Path, root+"/") || strings.HasPrefix(py.Target, root+"/")) {
		return info, py, errors.New("PYTHON_REQUIRED: select a trusted interpreter explicitly with HB_PROJECT_PYTHON")
	}
	path, err := safePath(root, entry, false, true)
	if err != nil {
		return info, py, err
	}
	in, err := os.Open(path)
	if err != nil {
		return info, py, err
	}
	defer in.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, py.Path, "-I", "-B", "-S", "-c", syntaxFacts)
	cmd.Stdin, cmd.Dir, cmd.Env = in, "/", []string{"PATH=/no-tools"}
	raw, err := cmd.Output()
	if err != nil || json.Unmarshal(raw, &info) != nil {
		return info, py, errors.New("Invalid Python program; check the entry point and interpreter.")
	}
	return info, py, nil
}

func (f facts) aliases() Object {
	out := Object{}
	for k, suffixes := range map[string][]string{"url": {"_BASE_URL", "_MODEL_URL"}, "key": {"_KEY", "_TOKEN"}, "model": {"_MODEL", "_MODEL_NAME"}} {
		var matches []string
		for _, name := range f.Names {
			if modelName.MatchString(name) && slices.ContainsFunc(suffixes, func(s string) bool { return strings.HasSuffix(name, s) }) {
				matches = append(matches, name)
			}
		}
		if len(matches) == 1 {
			out[k] = matches[0]
		}
	}
	return out
}

func (p *Project) checkProgram() error {
	entry := p.Agent.Runtime
	info, py, err := inspectProgram(p.Root, entry)
	if err != nil {
		return err
	}
	p.Interpreter = py
	if len(p.Agent.Env) == 0 {
		p.Agent.Env = info.aliases()
	}
	for _, module := range info.Modules {
		for _, name := range []string{module + ".py", module} {
			local := filepath.Join(filepath.Dir(entry), name)
			if _, err := os.Lstat(filepath.Join(p.Root, local)); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
			if !slices.ContainsFunc(p.Agent.Files, func(dep string) bool {
				dep = filepath.Clean(dep)
				return dep == local || strings.HasPrefix(dep, local+"/")
			}) {
				return fmt.Errorf("DEPENDENCY_REQUIRED: declare %s in agent.files", local)
			}
		}
	}
	for _, flags := range info.Required {
		if !slices.ContainsFunc(p.ProgramArgs(), func(arg string) bool { k, _, _ := strings.Cut(arg, "="); return slices.Contains(flags, k) }) {
			return errors.New("ARGUMENTS_REQUIRED: set agent.args for the required program flags")
		}
	}
	return nil
}
