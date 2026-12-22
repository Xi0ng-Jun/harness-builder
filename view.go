package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
)

const (
	viewMissing = "缺失（missing）"
	viewDash    = "—"
)

var viewCounters = []string{"requests", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "total_tokens"}

var viewPoolOrder = []string{"baseline", "developer", "dev", "delivery", "check", "exam", "side"}

var viewPoolNames = map[string]string{
	"baseline": "基线", "developer": "开发 agent", "dev": "开发运行",
	"delivery": "交付检查", "check": "接入检查", "exam": "考试", "side": "旁测",
}

var viewObjectNames = map[string]string{
	"delivered":               "交付版",
	"delivered-without-model": "交付版 · 禁用模型",
	"baseline":                "基线",
}

var viewOperations = map[string]struct{ label, field string }{
	"run":         {"运行", "run"},
	"score":       {"判卷", "score"},
	"enter":       {"环境命令", "enter"},
	"dev_session": {"开发会话", "session"},
	"op":          {"操作请求", "id"},
	"check":       {"接入检查", "check"},
	"exam":        {"考试", "exam"},
	"delivery":    {"交付检查", "designation"},
}

var viewVersionName = regexp.MustCompile(`^v[0-9]+$`)
var viewVersionFile = regexp.MustCompile(`^(v[0-9]+)(?:\.json)?$`)
var viewUTCTime = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\+00:00$`)
var viewNaiveTime = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d$`)

type viewEntry struct {
	Seq  int64
	Time string
	Kind string
	Data map[string]any
}

type viewRaw string

func viewUsageError(machine bool, message string) (int, bool) {
	if machine {
		issue := plan.Issue("USAGE_ERROR", "argv", message)
		row := plan.Object{
			"schema_version": 1,
			"stage":          "arguments",
			"ready":          false,
			"plan_id":        nil,
			"evaluation_id":  nil,
			"issues":         []plan.Object{issue},
			"next_action":    "check_usage",
			"next_command":   []string{"hb-host", "--help"},
		}
		_ = json.NewEncoder(os.Stdout).Encode(row)
	} else {
		fmt.Fprintln(os.Stderr, "hb-host:", message)
	}
	return 2, true
}

func viewFailure(err error) (int, bool) {
	fmt.Fprintln(os.Stderr, "hb-host:", err)
	return 1, true
}

func viewCLI(args []string, jsonMode bool) (int, bool) {
	hasView := slices.Contains(args, "view")
	state, out, number := "", "hb-view.html", ""
	machine := jsonMode
	i, found := 0, false
	flagValue := func(key string, inline bool, value string) (string, bool) {
		if !inline {
			i++
			if i >= len(args) {
				return "", false
			}
			value = args[i]
		}
		if value == "" {
			return "", false
		}
		return value, true
	}
	for i < len(args) {
		arg := args[i]
		if arg == "view" {
			found = true
			i++
			break
		}
		key, value, inline := strings.Cut(arg, "=")
		if !strings.HasPrefix(arg, "-") {
			return 0, false
		}
		switch key {
		case "--json":
			if inline {
				if hasView {
					return viewUsageError(machine, "invalid option "+arg)
				}
				return 0, false
			}
			machine = true
		case "--site", "--scenario":
			if _, ok := flagValue(key, inline, value); !ok {
				if hasView {
					return viewUsageError(machine, "argument "+key+": expected one argument")
				}
				return 0, false
			}
		case "--state":
			v, ok := flagValue(key, inline, value)
			if !ok {
				if hasView {
					return viewUsageError(machine, "argument "+key+": expected one argument")
				}
				return 0, false
			}
			state = v
		default:
			if hasView {
				return viewUsageError(machine, "unrecognized arguments: "+arg)
			}
			return 0, false
		}
		i++
	}
	if !found {
		return 0, false
	}
	for i < len(args) {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			return viewUsageError(machine, "unrecognized arguments: "+arg)
		}
		key, value, inline := strings.Cut(arg, "=")
		switch key {
		case "--json":
			if inline {
				return viewUsageError(machine, "invalid option "+arg)
			}
			machine = true
		case "--out":
			v, ok := flagValue(key, inline, value)
			if !ok {
				return viewUsageError(machine, "argument "+key+": expected one argument")
			}
			out = v
		case "--experiment":
			v, ok := flagValue(key, inline, value)
			if !ok {
				return viewUsageError(machine, "argument "+key+": expected one argument")
			}
			number = v
		case "--state":
			v, ok := flagValue(key, inline, value)
			if !ok {
				return viewUsageError(machine, "argument "+key+": expected one argument")
			}
			state = v
		case "--site", "--scenario":
			if _, ok := flagValue(key, inline, value); !ok {
				return viewUsageError(machine, "argument "+key+": expected one argument")
			}
		default:
			return viewUsageError(machine, "unrecognized arguments: "+arg)
		}
		i++
	}
	if state != "" && number != "" {
		return viewFailure(errors.New("Use either an experiment number or explicit --state/--scenario, not both."))
	}
	if state == "" {
		if number != "" {
			if !experimentID.MatchString(number) {
				return viewFailure(errors.New("Use a six-digit experiment ID from hb-host results --list."))
			}
			root, err := os.Getwd()
			if err != nil {
				return viewFailure(err)
			}
			state = experiment.StatePath(root, number)
		} else {
			root, err := os.Getwd()
			if err != nil {
				return viewFailure(err)
			}
			_, latest, err := experiment.LatestState(root)
			if err != nil {
				return viewFailure(err)
			}
			if latest != "" {
				state = latest
			} else {
				info, err := os.Lstat("project.toml")
				if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
					if errors.Is(err, os.ErrNotExist) {
						return viewUsageError(machine, "the following arguments are required: --state")
					}
					return viewFailure(errors.New("Invalid project state path"))
				}
				raw, err := os.ReadFile("project.toml")
				if err != nil {
					return viewFailure(err)
				}
				var cfg struct {
					State string `toml:"state"`
				}
				cfg.State = "state"
				if toml.Unmarshal(raw, &cfg) != nil || strings.TrimSpace(cfg.State) == "" {
					return viewFailure(errors.New("Invalid project state path"))
				}
				name := cfg.State
				if strings.HasPrefix(name, "~/") || name == "~" {
					home, err := os.UserHomeDir()
					if err == nil {
						name = filepath.Join(home, strings.TrimPrefix(name, "~"))
					}
				}
				if !filepath.IsAbs(name) {
					name = filepath.Join(root, name)
				}
				state = name
			}
		}
	}
	target, err := viewWrite(state, out)
	if err != nil {
		return viewFailure(err)
	}
	fmt.Println(target)
	return 0, true
}

func viewPyFloat(f float64) string {
	if math.IsNaN(f) {
		return "nan"
	}
	if math.IsInf(f, 1) {
		return "inf"
	}
	if math.IsInf(f, -1) {
		return "-inf"
	}
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	s := strconv.FormatFloat(f, 'e', -1, 64)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	parts := strings.SplitN(s, "e", 2)
	digits := strings.Replace(parts[0], ".", "", 1)
	exp, _ := strconv.Atoi(parts[1])
	var out string
	if exp < -4 || exp >= 16 {
		if len(digits) > 1 {
			out = digits[:1] + "." + digits[1:]
		} else {
			out = digits
		}
		out += "e" + fmt.Sprintf("%+03d", exp)
	} else if exp >= 0 {
		if len(digits) <= exp+1 {
			out = digits + strings.Repeat("0", exp+1-len(digits)) + ".0"
		} else {
			out = digits[:exp+1] + "." + digits[exp+1:]
		}
	} else {
		out = "0." + strings.Repeat("0", -exp-1) + digits
	}
	if neg {
		out = "-" + out
	}
	return out
}

func viewPyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return viewPyFloat(x)
	case json.Number:
		if strings.ContainsAny(x.String(), ".eE") {
			f, err := x.Float64()
			if err == nil {
				return viewPyFloat(f)
			}
		}
		return x.String()
	case []any:
		parts := make([]string, len(x))
		for i, item := range x {
			parts[i] = viewPyStr(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		return fmt.Sprint(v)
	}
}

func viewEscape(v any) string {
	if v == nil {
		return viewDash
	}
	s := viewPyStr(v)
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#x27;").Replace(s)
}

func viewMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func viewList(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}

func viewString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func viewStringList(v any) []string {
	list := viewList(v)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		} else {
			out = append(out, viewPyStr(item))
		}
	}
	return out
}

func viewTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case []any:
		return len(x) != 0
	case map[string]any:
		return len(x) != 0
	default:
		return true
	}
}

func viewEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if af, ok := viewFloat(a); ok {
		if bf, ok := viewFloat(b); ok {
			return af == bf
		}
		return false
	}
	switch x := a.(type) {
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	default:
		return reflectEqual(a, b)
	}
}

func reflectEqual(a, b any) bool {
	ra, rb := fmt.Sprintf("%#v", a), fmt.Sprintf("%#v", b)
	return ra == rb
}

func viewKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "n:"
	case string:
		return "s:" + x
	case bool:
		if x {
			return "b:1"
		}
		return "b:0"
	case int64:
		return "i:" + strconv.FormatInt(x, 10)
	case float64:
		return "f:" + strconv.FormatFloat(x, 'g', -1, 64)
	default:
		return "v:" + viewPyStr(v)
	}
}

func viewFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func viewFloatVal(v any) float64 {
	f, _ := viewFloat(v)
	return f
}

func viewAdd(a, b any) any {
	af, aok := viewFloat(a)
	bf, bok := viewFloat(b)
	if !aok || !bok {
		return a
	}
	_, ai := a.(int64)
	_, bi := b.(int64)
	if ai && bi {
		return a.(int64) + b.(int64)
	}
	return af + bf
}

func viewStrictInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case json.Number:
		if strings.ContainsAny(x.String(), ".eE") {
			return 0, false
		}
		n, err := x.Int64()
		return n, err == nil
	default:
		return 0, false
	}
}

func viewIntDefault(v any, def int64) int64 {
	if n, ok := viewStrictInt(v); ok {
		return n
	}
	return def
}

func viewRound(v any, digits int) any {
	if i, ok := v.(int64); ok {
		return i
	}
	f, _ := viewFloat(v)
	scale := math.Pow10(digits)
	return math.RoundToEven(f*scale) / scale
}

func viewRoundFloat(v float64, digits int) float64 {
	scale := math.Pow10(digits)
	return math.RoundToEven(v*scale) / scale
}

func viewFormatG(f float64, prec int) string {
	return strconv.FormatFloat(f, 'g', prec, 64)
}

func viewNum(v any) string {
	switch x := v.(type) {
	case float64:
		return viewFormatG(viewRoundFloat(x, 3), 6)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case json.Number:
		if strings.ContainsAny(x.String(), ".eE") {
			f, err := x.Float64()
			if err == nil {
				return viewFormatG(viewRoundFloat(f, 3), 6)
			}
		}
		return x.String()
	default:
		return viewPyStr(v)
	}
}

func viewCompact(v any) string {
	if _, ok := viewFloat(v); !ok {
		return viewPyStr(v)
	}
	f := viewFloatVal(v)
	abs := math.Abs(f)
	if abs >= 1e9 {
		return fmt.Sprintf("%.1fB", f/1e9)
	}
	if abs >= 1e6 {
		return fmt.Sprintf("%.1fM", f/1e6)
	}
	if abs >= 1e4 {
		return fmt.Sprintf("%.1fK", f/1e3)
	}
	if i, ok := viewStrictInt(v); ok {
		s := strconv.FormatInt(i, 10)
		var b strings.Builder
		for idx, r := range s {
			if idx > 0 && r != '-' && (len(s)-idx)%3 == 0 {
				b.WriteByte(',')
			}
			b.WriteRune(r)
		}
		return b.String()
	}
	return viewNum(v)
}

func viewFormatScore(v any) string {
	if v == nil {
		return viewDash
	}
	switch x := v.(type) {
	case float64:
		return viewPyFloat(viewRoundFloat(x, 6))
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case json.Number:
		if strings.ContainsAny(x.String(), ".eE") {
			f, err := x.Float64()
			if err == nil {
				return viewPyFloat(viewRoundFloat(f, 6))
			}
		}
		return x.String()
	default:
		return viewPyStr(v)
	}
}

func viewFormatDelta(delta float64, approx bool) string {
	val := viewRoundFloat(delta, 6)
	if val == 0 {
		val = 0
	}
	text := "0"
	if val > 0 {
		text = "+" + viewPyFloat(val)
	} else if val < 0 {
		text = viewPyFloat(val)
	}
	if approx {
		text += "*"
	}
	return text
}

func viewDurationText(seconds any, noneText string) string {
	if seconds == nil {
		return noneText
	}
	f, ok := viewFloat(seconds)
	if !ok {
		return noneText
	}
	if f > 60 {
		minutes := int(math.RoundToEven(f / 60))
		if minutes < 1 {
			minutes = 1
		}
		hours, mins := minutes/60, minutes%60
		if hours != 0 {
			return fmt.Sprintf("%dh %dm", hours, mins)
		}
		return fmt.Sprintf("%dm", mins)
	}
	if f >= 1 {
		return viewFormatG(viewRoundFloat(f, 1), 6) + "s"
	}
	return viewFormatG(viewRoundFloat(f, 3), 6) + "s"
}

func viewNormalize(v any) any {
	switch x := v.(type) {
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			if n, err := x.Int64(); err == nil {
				return n
			}
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, value := range x {
			out[k] = viewNormalize(value)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, value := range x {
			out[i] = viewNormalize(value)
		}
		return out
	default:
		return v
	}
}

func viewPath(root string, parts ...string) (string, error) {
	path := root
	for _, name := range parts {
		if strings.HasPrefix(name, "/") || filepath.IsAbs(name) {
			return "", fmt.Errorf("不安全的路径：%s", name)
		}
		for _, part := range strings.Split(name, "/") {
			if part == "" || part == "." {
				continue
			}
			if part == ".." {
				return "", fmt.Errorf("不安全的路径：%s", name)
			}
			path = filepath.Join(path, part)
			info, err := os.Lstat(path)
			if err == nil && info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("不读取符号链接：%s", path)
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
	}
	return path, nil
}

func viewResolveMissing(path string) (string, error) {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	cur, tail := path, []string{}
	for {
		if _, err := os.Lstat(cur); err == nil {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func viewWithin(root, path string) bool {
	if root == "/" {
		return strings.HasPrefix(path, "/")
	}
	return path == root || strings.HasPrefix(path, root+string(os.PathSeparator))
}

func viewCheckRoot(state string) (string, error) {
	abs, err := filepath.Abs(state)
	if err != nil {
		return "", err
	}
	root := filepath.Clean(abs)
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("状态目录不存在：%s", root)
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("状态目录不能是符号链接：%s", root)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("状态目录不存在：%s", root)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil || real != root {
		return "", fmt.Errorf("状态目录不能经过符号链接：%s", root)
	}
	return root, nil
}

func viewNoSymlinkPath(path string) error {
	cur := string(os.PathSeparator)
	for _, part := range strings.Split(strings.TrimPrefix(filepath.Clean(path), string(os.PathSeparator)), string(os.PathSeparator)) {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("输出路径不能经过符号链接：%s", cur)
		}
	}
	return nil
}

func viewJSONLines(path string) ([]map[string]any, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("不是普通文件：%s", path)
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	out := []map[string]any{}
	lineNo := 0
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			lineNo++
			if len(bytes.TrimSpace(line)) != 0 {
				value, decodeErr := identity.Decode(line)
				if decodeErr != nil {
					if !bytes.HasSuffix(line, []byte("\n")) && errors.Is(readErr, io.EOF) {
						return out, nil
					}
					return nil, fmt.Errorf("%s:%d: 无法读取 JSON", path, lineNo)
				}
				normalized := viewNormalize(value)
				obj, ok := normalized.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("%s:%d: 不是 JSON 对象", path, lineNo)
				}
				out = append(out, obj)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	return out, nil
}

func viewReadLedger(root string) ([]viewEntry, bool, error) {
	path, err := viewPath(root, "ledger/ledger.jsonl")
	if err != nil {
		return nil, false, err
	}
	rows, err := viewJSONLines(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []viewEntry{}, true, nil
		}
		return nil, false, err
	}
	entries := make([]viewEntry, 0, len(rows))
	for _, row := range rows {
		seq, ok := viewStrictInt(row["seq"])
		if !ok {
			return nil, false, errors.New("invalid ledger sequence")
		}
		kind, ok := row["kind"].(string)
		if !ok {
			return nil, false, errors.New("invalid ledger kind")
		}
		stamp, ok := row["time"].(string)
		if !ok {
			return nil, false, errors.New("invalid ledger time")
		}
		data, ok := row["data"].(map[string]any)
		if !ok || data == nil {
			return nil, false, errors.New("invalid ledger payload")
		}
		entries = append(entries, viewEntry{Seq: seq, Time: stamp, Kind: kind, Data: data})
	}
	return entries, false, nil
}

func viewWrite(state, out string) (string, error) {
	absState, err := filepath.Abs(state)
	if err != nil {
		return "", err
	}
	cleanState := filepath.Clean(absState)
	absOut, err := filepath.Abs(out)
	if err != nil {
		return "", err
	}
	target := filepath.Clean(absOut)
	if viewWithin(cleanState, target) {
		return "", fmt.Errorf("输出文件不能在状态目录内 (inside state directory)：%s", out)
	}
	parentResolved, err := viewResolveMissing(filepath.Dir(target))
	if err != nil {
		return "", err
	}
	if viewWithin(cleanState, parentResolved) {
		return "", fmt.Errorf("输出文件不能在状态目录内 (inside state directory)：%s", out)
	}
	targetResolved, err := viewResolveMissing(target)
	if err != nil {
		return "", err
	}
	if viewWithin(cleanState, targetResolved) {
		return "", fmt.Errorf("输出文件不能在状态目录内 (inside state directory)：%s", out)
	}
	if err = viewNoSymlinkPath(target); err != nil {
		return "", err
	}
	root, err := viewCheckRoot(state)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(target)
	if err == nil {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("不能写入特殊文件、目录或硬链接：%s", out)
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink > 1 {
			return "", fmt.Errorf("不能写入特殊文件、目录或硬链接：%s", out)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(target)
	if info, err := os.Lstat(parent); err != nil || !info.IsDir() {
		if err == nil {
			err = errors.New("output directory is not a directory")
		}
		return "", err
	}
	page, err := viewRender(root)
	if err != nil {
		return "", err
	}
	scratch, err := os.MkdirTemp(parent, ".hb-view-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(scratch)
	tmp := filepath.Join(scratch, "view.html")
	if err = os.WriteFile(tmp, []byte(page), 0600); err != nil {
		return "", err
	}
	if err = os.Chmod(tmp, 0600); err != nil {
		return "", err
	}
	if err = os.Rename(tmp, target); err != nil {
		return "", err
	}
	return targetResolved, nil
}

type viewCosts struct {
	order []string
	pools map[string]map[string]any
}

func viewEmptyUsage() map[string]any {
	out := map[string]any{}
	for _, k := range viewCounters {
		out[k] = int64(0)
	}
	out["records"] = []int64{}
	return out
}

func viewUsage(entries []viewEntry) map[string]any {
	total := viewEmptyUsage()
	seqs := []int64{}
	for _, e := range entries {
		uval, ok := e.Data["usage"]
		if !ok || !viewTruthy(uval) {
			continue
		}
		u := viewMap(uval)
		if u == nil {
			continue
		}
		for _, k := range viewCounters {
			val, ok := u[k]
			if !ok || val == nil {
				continue
			}
			total[k] = viewAdd(total[k], val)
		}
		seqs = append(seqs, e.Seq)
	}
	total["records"] = seqs
	return total
}

func viewBuildCosts(entries []viewEntry) *viewCosts {
	buckets := map[string][]viewEntry{}
	order := slices.Clone(viewPoolOrder)
	seen := map[string]bool{}
	for _, p := range order {
		seen[p] = true
	}
	for _, e := range entries {
		d := e.Data
		pool := ""
		if e.Kind == "dev_session_finished" {
			pool = "developer"
		} else if e.Kind == "run_aborted" || e.Kind == "run_finished" {
			areaVal, ok := d["area"]
			area := "dev"
			if ok {
				area = viewPyStr(areaVal)
			}
			if viewTruthy(d["pool"]) {
				pool = viewPyStr(d["pool"])
			} else if area == "dev/trial" {
				pool = "delivery"
			} else {
				pool = strings.Split(area, "/")[0]
			}
		} else {
			continue
		}
		buckets[pool] = append(buckets[pool], e)
		if !seen[pool] {
			seen[pool] = true
			order = append(order, pool)
		}
	}
	costs := &viewCosts{order: order, pools: map[string]map[string]any{}}
	for _, pool := range order {
		costs.pools[pool] = viewUsage(buckets[pool])
	}
	return costs
}

func (c *viewCosts) get(pool string) map[string]any {
	if c == nil {
		return viewEmptyUsage()
	}
	if u, ok := c.pools[pool]; ok {
		return u
	}
	return viewEmptyUsage()
}

type viewPendingItem struct {
	op          string
	area, ident any
	entry       *viewEntry
}

type viewPendingSet struct {
	order []*viewPendingItem
	byKey map[string]*viewPendingItem
}

func viewPending(entries []viewEntry) *viewPendingSet {
	out := &viewPendingSet{byKey: map[string]*viewPendingItem{}}
	for i := range entries {
		e := &entries[i]
		idx := strings.LastIndex(e.Kind, "_")
		op, action := "", e.Kind
		if idx >= 0 {
			op, action = e.Kind[:idx], e.Kind[idx+1:]
		}
		info, ok := viewOperations[op]
		if !ok {
			continue
		}
		d := e.Data
		var area any
		if op == "run" || op == "score" || op == "enter" {
			area = d["area"]
		}
		ident := d[info.field]
		key := op + "\x00" + viewKey(area) + "\x00" + viewKey(ident)
		switch action {
		case "started", "request", "frozen":
			if item, exists := out.byKey[key]; exists {
				item.entry = e
				item.area, item.ident = area, ident
			} else {
				item := &viewPendingItem{op: op, area: area, ident: ident, entry: e}
				out.byKey[key] = item
				out.order = append(out.order, item)
			}
		case "finished", "aborted", "done", "closed", "checked":
			if item, exists := out.byKey[key]; exists {
				delete(out.byKey, key)
				out.order = slices.DeleteFunc(out.order, func(x *viewPendingItem) bool { return x == item })
			}
		}
	}
	return out
}

type viewLatestItem struct {
	area, ident string
	entry       *viewEntry
}

type viewLatestSet struct {
	order []*viewLatestItem
	byKey map[string]*viewLatestItem
}

func viewLatest(entries []viewEntry, event string) *viewLatestSet {
	out := &viewLatestSet{byKey: map[string]*viewLatestItem{}}
	started, aborted, finished := event+"_started", event+"_aborted", event+"_finished"
	for i := range entries {
		e := &entries[i]
		if e.Kind != started && e.Kind != aborted && e.Kind != finished {
			continue
		}
		area := viewPyStr(e.Data["area"])
		ident := viewPyStr(e.Data[event])
		key := area + "\x00" + ident
		if item, ok := out.byKey[key]; ok {
			item.entry = e
		} else {
			item := &viewLatestItem{area: area, ident: ident, entry: e}
			out.byKey[key] = item
			out.order = append(out.order, item)
		}
	}
	return out
}

func viewElapsed(stamp string, now time.Time) *int64 {
	if stamp == "" || viewNaiveTime.MatchString(stamp) {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return nil
	}
	seconds := int64(now.Sub(t).Seconds())
	if seconds < 0 {
		seconds = 0
	}
	return &seconds
}

func viewLockText(root string) string {
	path, err := viewPath(root, "busy.lock")
	if err != nil {
		return "无法读取 busy.lock 的内容"
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "busy.lock：" + viewMissing
	}
	if err != nil {
		return "无法读取 busy.lock 的内容"
	}
	if !info.Mode().IsRegular() {
		return "无法读取 busy.lock"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "busy.lock：" + viewMissing
		}
		return "无法读取 busy.lock 的内容"
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "busy.lock 为空"
	}
	value, err := identity.Decode([]byte(text))
	if err != nil {
		return "无法读取 busy.lock 的内容"
	}
	data := viewMap(viewNormalize(value))
	if data == nil {
		return "无法读取 busy.lock 的内容"
	}
	pidVal, hasPid := data["pid"]
	whatVal, hasWhat := data["what"]
	if !hasPid || !hasWhat {
		return "无法读取 busy.lock 的内容"
	}
	exists := "无法确认此 PID 是否存在"
	if pid, ok := viewStrictInt(pidVal); ok && pid > 0 && pid <= math.MaxInt32 {
		err = syscall.Kill(int(pid), 0)
		switch {
		case err == nil:
			exists = "此 PID 在本机存在"
		case errors.Is(err, syscall.ESRCH):
			exists = "此 PID 在本机不存在"
		case errors.Is(err, syscall.EPERM):
			exists = "此 PID 在本机存在（无权限）"
		}
	}
	return fmt.Sprintf("busy.lock 写的是 %s，pid %s；%s", viewPyStr(whatVal), viewPyStr(pidVal), exists)
}

func viewLiveUsage(root string, entries []viewEntry, session *viewEntry) (any, map[string]any) {
	owners := map[string]bool{"developer/" + viewString(session.Data["session"]): true}
	settled := map[string]bool{}
	for i := range entries {
		e := &entries[i]
		d := e.Data
		if e.Seq >= session.Seq &&
			(e.Kind == "run_started" || e.Kind == "run_finished" || e.Kind == "run_aborted") &&
			viewEqual(d["area"], "dev") && viewDevPool(d) {
			owner := "dev/runs/" + viewString(d["run"])
			owners[owner] = true
			if e.Kind != "run_started" {
				settled[owner] = true
			}
		}
	}
	extra := map[string]any{}
	for _, k := range viewCounters {
		extra[k] = int64(0)
	}
	var requests any = int64(0)
	path, err := viewPath(root, "model-requests.jsonl")
	if err != nil {
		return nil, map[string]any{}
	}
	rows, err := viewJSONLines(path)
	if err != nil {
		return nil, map[string]any{}
	}
	for _, row := range rows {
		owner, ok := row["owner"].(string)
		if !ok || !owners[owner] || !viewDevPool(row) {
			continue
		}
		requests = viewAdd(requests, viewNumDefault(row["requests"], 0))
		if !settled[owner] {
			for _, k := range viewCounters {
				extra[k] = viewAdd(extra[k], viewNumDefault(row[k], 0))
			}
		}
	}
	return requests, extra
}

func viewStringDefault(obj map[string]any, key, def string) string {
	value, ok := obj[key]
	if !ok {
		return def
	}
	if s, ok := value.(string); ok {
		return s
	}
	return def
}

func viewDevPool(obj map[string]any) bool {
	value, ok := obj["pool"]
	if !ok {
		return true
	}
	s, isString := value.(string)
	return isString && s == "dev"
}

func viewNumDefault(value any, def any) any {
	if value == nil {
		return def
	}
	if _, ok := viewFloat(value); ok {
		return value
	}
	return def
}

type viewUsageRow struct {
	label string
	value any
	cap   any
}

type viewDevState struct {
	pending         *viewPendingSet
	sessions        []*viewPendingItem
	finished        []map[string]any
	finishedSeconds any
	live            *viewLive
	usage           []viewUsageRow
}

type viewLive struct {
	session  any
	requests any
}

func viewBuildDevState(root string, entries []viewEntry, config map[string]any, costs *viewCosts, now time.Time) *viewDevState {
	pending := viewPending(entries)
	sessions := []*viewPendingItem{}
	for _, item := range pending.order {
		if item.op == "dev_session" {
			sessions = append(sessions, item)
		}
	}
	finished := []map[string]any{}
	var finishedSeconds any = int64(0)
	for i := range entries {
		if entries[i].Kind == "dev_session_finished" {
			d := entries[i].Data
			finished = append(finished, d)
			sec := d["seconds"]
			if sec == nil {
				sec = int64(0)
			}
			finishedSeconds = viewAdd(finishedSeconds, sec)
		}
	}
	finishedSeconds = viewRound(finishedSeconds, 3)
	seconds := finishedSeconds
	used := map[string]any{}
	for _, k := range viewCounters {
		used[k] = viewAdd(costs.get("developer")[k], costs.get("dev")[k])
	}
	var live *viewLive
	if len(sessions) > 0 {
		current := sessions[len(sessions)-1].entry
		if elapsed := viewElapsed(current.Time, now); elapsed != nil {
			seconds = viewAdd(seconds, *elapsed)
		}
		requests, extra := viewLiveUsage(root, entries, current)
		for k, n := range extra {
			if _, ok := used[k]; ok {
				used[k] = viewAdd(used[k], n)
			}
		}
		reqText := any(viewMissing)
		if requests != nil {
			reqText = requests
		}
		live = &viewLive{session: current.Data["session"], requests: reqText}
	}
	limits := viewMap(config["limits"])
	caps := viewMap(limits["dev_budget"])
	if caps == nil {
		caps = map[string]any{}
	}
	keys := []string{"requests"}
	extraKeys := []string{}
	for k := range caps {
		if k != "requests" {
			extraKeys = append(extraKeys, k)
		}
	}
	sort.Strings(extraKeys)
	keys = append(keys, extraKeys...)
	usage := []viewUsageRow{{label: "开发时间（秒）", value: seconds, cap: limits["dev_seconds"]}}
	for _, k := range keys {
		value := any(int64(0))
		if v, ok := used[k]; ok {
			value = v
		}
		usage = append(usage, viewUsageRow{label: k, value: value, cap: caps[k]})
	}
	return &viewDevState{pending: pending, sessions: sessions, finished: finished, finishedSeconds: finishedSeconds, live: live, usage: usage}
}

type viewDelivery struct {
	named    *viewEntry
	checked  *viewEntry
	accepted map[string]any
}

func viewDeliveryState(entries []viewEntry) *viewDelivery {
	out := &viewDelivery{}
	for i := range entries {
		e := &entries[i]
		if e.Kind == "delivery_designated" {
			out.named = e
		} else if e.Kind == "delivery_checked" {
			out.checked = e
		}
	}
	if out.named != nil && out.checked != nil && out.checked.Seq >= out.named.Seq {
		d := out.checked.Data
		if viewEqual(d["outcome"], "passed") && viewEqual(d["version"], out.named.Data["version"]) {
			out.accepted = d
		}
	}
	return out
}

type viewScoreValue struct {
	text   string
	number any
	status string
}

func viewScore(root string, spec map[string]any, area, folder, ident string) (string, any) {
	fileVal, hasFile := spec["file"]
	if !hasFile {
		return "无法读取分数", nil
	}
	file, ok := fileVal.(string)
	if !ok {
		return "无法读取分数", nil
	}
	path, err := viewPath(root, area, folder, ident, "score", file)
	if err != nil {
		return "无法读取分数", nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "分数文件" + viewMissing, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return "无法读取分数", nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "分数文件" + viewMissing, nil
		}
		return "无法读取分数", nil
	}
	if !utf8.Valid(raw) {
		return "无法读取分数", nil
	}
	var value any
	if _, hasKey := spec["key"]; hasKey {
		key, ok := spec["key"].(string)
		if !ok {
			return "无法读取分数", nil
		}
		decoded, err := identity.Decode(raw)
		if err != nil {
			return "无法读取分数", nil
		}
		value = viewNormalize(decoded)
		for _, part := range strings.Split(key, ".") {
			obj, ok := value.(map[string]any)
			if !ok {
				return "无法读取分数", nil
			}
			next, exists := obj[part]
			if !exists {
				return "无法读取分数", nil
			}
			value = next
		}
		if _, isInt := value.(int64); !isInt {
			if _, isFloat := value.(float64); !isFloat {
				return "无法读取分数", nil
			}
		}
	} else {
		value = strings.TrimSpace(string(raw))
	}
	score, ok := viewFloat(value)
	if !ok && value != nil {
		if s, isString := value.(string); isString {
			f, err := strconv.ParseFloat(s, 64)
			if err == nil {
				score, ok = f, true
			}
		}
	}
	if ok && !math.IsInf(score, 0) && !math.IsNaN(score) {
		return viewPyFloat(score), score
	}
	return "无法读取分数", nil
}

func viewResult(root string, spec map[string]any, e *viewEntry, kind string) viewScoreValue {
	d := e.Data
	if strings.HasSuffix(e.Kind, "_started") {
		return viewScoreValue{text: "正在进行", status: "running"}
	}
	if strings.HasSuffix(e.Kind, "_aborted") {
		errVal, ok := d["error"]
		if !ok {
			errVal = viewDash
		}
		return viewScoreValue{text: "已中止：" + viewPyStr(errVal), status: "aborted"}
	}
	area := viewString(d["area"])
	ident := viewString(d[kind])
	value, number := viewScore(root, spec, area, kind+"s", ident)
	status := "noscore"
	if number != nil {
		status = "scored"
	}
	invalid := viewMap(d["invalid"])
	verdict := ""
	if invalid != nil {
		verdict = viewString(invalid["verdict"])
	}
	if verdict == "invalid" {
		reason, ok := invalid["reason"]
		if !ok {
			reason = viewDash
		}
		value += "（无效：" + viewPyStr(reason) + "）"
		number, status = nil, "invalid"
	} else if verdict == "check_error" {
		value += "（无效判定出错）"
		number, status = nil, "invalid"
	}
	result := viewMap(d["score_result"])
	if result == nil {
		result = map[string]any{}
	}
	timedOut := viewTruthy(result["timed_out"])
	exitCode, hasExit := result["exit_code"]
	if !hasExit {
		exitCode = int64(0)
	}
	if timedOut || !viewEqual(exitCode, int64(0)) {
		if timedOut {
			value += "（判卷超时）"
		} else {
			value += "（判卷退出码：" + viewPyStr(exitCode) + "）"
		}
	}
	return viewScoreValue{text: value, number: number, status: status}
}

type viewSitting struct {
	id     any
	start  map[string]any
	rows   []map[string]any
	end    *viewEntry
	comp   *viewExamComparison
	status string
}

type viewExamRow struct {
	object       string
	version      any
	model        bool
	aggregate    any
	delta        any
	deltaApprox  bool
	deltaText    string
	tasks        map[string]any
	seconds      any
	finishedRuns int
	requests     any
	totalTokens  any
	usageRuns    int
	hasMissing   bool
}

type viewExamComparison struct {
	baseline any
	rows     []*viewExamRow
}

type viewRunKey struct {
	area, run string
}

type viewSittings struct {
	sittings   []*viewSitting
	side       []map[string]any
	runEntries map[viewRunKey]*viewEntry
}

func viewBuildSittings(entries []viewEntry) *viewSittings {
	out := &viewSittings{runEntries: map[viewRunKey]*viewEntry{}}
	byID := map[string]*viewSitting{}
	for i := range entries {
		e := &entries[i]
		d := e.Data
		xid := d["exam"]
		key := viewKey(xid)
		switch e.Kind {
		case "exam_started":
			s := &viewSitting{id: xid, start: d, rows: []map[string]any{}}
			if _, exists := byID[key]; exists {
				for j, existing := range out.sittings {
					if existing == byID[key] {
						out.sittings[j] = s
						break
					}
				}
			} else {
				out.sittings = append(out.sittings, s)
			}
			byID[key] = s
		case "exam_run":
			if s, exists := byID[key]; exists {
				s.rows = append(s.rows, d)
			}
		case "exam_finished", "exam_closed":
			if s, exists := byID[key]; exists {
				s.end = e
			}
		case "side_run":
			out.side = append(out.side, d)
		case "run_finished":
			if viewTruthy(d["area"]) && viewTruthy(d["run"]) {
				out.runEntries[viewRunKey{viewString(d["area"]), viewString(d["run"])}] = e
			}
		}
	}
	for _, s := range out.sittings {
		s.comp = viewBuildExamComparison(s.start, s.rows, s.end, out.runEntries)
		if s.end == nil {
			s.status = "尚未结束"
		} else if s.end.Kind == "exam_finished" {
			s.status = "已结束"
		} else {
			s.status = "已按现状关闭"
		}
	}
	return out
}

func viewAggregate(name string, vals []any) any {
	if len(vals) == 0 {
		return nil
	}
	switch name {
	case "mean":
		sum := 0.0
		for _, v := range vals {
			sum += viewFloatVal(v)
		}
		return sum / float64(len(vals))
	case "sum":
		sum := 0.0
		for _, v := range vals {
			sum += viewFloatVal(v)
		}
		return sum
	case "min":
		best := vals[0]
		bf := viewFloatVal(best)
		for _, v := range vals[1:] {
			f := viewFloatVal(v)
			if f < bf {
				best, bf = v, f
			}
		}
		return best
	case "max":
		best := vals[0]
		bf := viewFloatVal(best)
		for _, v := range vals[1:] {
			f := viewFloatVal(v)
			if f > bf {
				best, bf = v, f
			}
		}
		return best
	case "median":
		copied := slices.Clone(vals)
		sort.SliceStable(copied, func(i, j int) bool {
			return viewFloatVal(copied[i]) < viewFloatVal(copied[j])
		})
		n := len(copied)
		if n%2 == 1 {
			return copied[n/2]
		}
		return (viewFloatVal(copied[n/2-1]) + viewFloatVal(copied[n/2])) / 2
	default:
		return nil
	}
}

func viewBuildExamComparison(start map[string]any, examRuns []map[string]any, end *viewEntry, runEntries map[viewRunKey]*viewEntry) *viewExamComparison {
	objects := viewList(start["objects"])
	tasks := viewStringList(start["tasks"])
	settings := viewMap(start["settings"])
	if settings == nil {
		settings = map[string]any{}
	}
	repeats := viewIntDefault(settings["repeats"], 1)
	aggName := "mean"
	if v, ok := settings["aggregate"]; ok {
		aggName = viewString(v)
	}
	aggFn := aggName
	if aggName != "mean" && aggName != "median" && aggName != "min" && aggName != "max" && aggName != "sum" {
		aggFn = ""
	}
	failureScore := any(int64(0))
	if v, ok := settings["failure_score"]; ok {
		failureScore = v
	}
	var results map[string]any
	if end != nil {
		results = viewMap(end.Data["results"])
	}
	byName := map[string]map[string]any{}
	objectNames := []string{}
	for _, raw := range objects {
		obj := viewMap(raw)
		if obj == nil {
			continue
		}
		name := viewString(obj["name"])
		byName[name] = obj
		objectNames = append(objectNames, name)
	}
	preferred := []string{"delivered", "baseline", "delivered-without-model"}
	ordered := []string{}
	for _, name := range preferred {
		if _, ok := byName[name]; ok {
			ordered = append(ordered, name)
		}
	}
	for _, name := range objectNames {
		if !slices.Contains(preferred, name) {
			ordered = append(ordered, name)
		}
	}
	var baselineName any
	if _, ok := byName["baseline"]; ok {
		baselineName = "baseline"
	} else {
		others := []string{}
		for _, name := range objectNames {
			if name != "delivered" && name != "delivered-without-model" {
				others = append(others, name)
			}
		}
		if len(others) == 1 {
			baselineName = others[0]
		}
	}
	type attemptKey struct {
		repeat int64
		task   string
		object string
	}
	attempts := map[attemptKey][]map[string]any{}
	for _, d := range examRuns {
		key := attemptKey{viewIntDefault(d["repeat"], 0), viewString(d["task"]), viewString(d["object"])}
		attempts[key] = append(attempts[key], d)
	}
	rows := []*viewExamRow{}
	for _, name := range ordered {
		obj := byName[name]
		secondsSum := 0.0
		finishedRuns := 0
		var requestsSum any = int64(0)
		var tokensSum any = int64(0)
		usageRuns := 0
		taskScores := map[string]any{}
		for _, task := range tasks {
			vals := []any{}
			for repeat := int64(1); repeat <= repeats; repeat++ {
				slotRuns := attempts[attemptKey{repeat, task, name}]
				for _, d := range slotRuns {
					finished := runEntries[viewRunKey{viewString(d["area"]), viewString(d["run"])}]
					if finished == nil {
						continue
					}
					fdata := finished.Data
					runResult := viewMap(fdata["run_result"])
					if runResult != nil {
						if sec, exists := runResult["seconds"]; exists && sec != nil {
							secondsSum += viewFloatVal(sec)
							finishedRuns++
						}
					}
					if usageVal, exists := fdata["usage"]; exists && usageVal != nil {
						usageRuns++
						if u := viewMap(usageVal); u != nil {
							requestsSum = viewAdd(requestsSum, viewNumDefault(u["requests"], int64(0)))
							tokensSum = viewAdd(tokensSum, viewNumDefault(u["total_tokens"], int64(0)))
						}
					}
				}
				if len(slotRuns) > 0 {
					last := slotRuns[len(slotRuns)-1]
					outcome := viewString(last["outcome"])
					if outcome == "scored" {
						vals = append(vals, last["score"])
					} else if outcome == "no_score" {
						vals = append(vals, failureScore)
					}
				}
			}
			if len(vals) > 0 && aggFn != "" {
				taskScores[task] = viewAggregate(aggFn, vals)
			} else {
				taskScores[task] = nil
			}
		}
		var agg any
		hasMissing := false
		if results != nil {
			if resVal, ok := results[name]; ok {
				if res := viewMap(resVal); res != nil {
					agg = res["aggregate"]
					missingList := viewList(res["without_valid_run"])
					hasMissing = viewTruthy(res["no_score"]) || len(missingList) > 0
				}
			}
		}
		model := true
		if val, ok := obj["model"]; ok {
			model = viewTruthy(val)
		}
		row := &viewExamRow{
			object: name, version: obj["version"], model: model, aggregate: agg,
			deltaText: viewDash, tasks: taskScores, requests: nil, totalTokens: nil,
			finishedRuns: finishedRuns, usageRuns: usageRuns, hasMissing: hasMissing,
		}
		if finishedRuns > 0 {
			row.seconds = viewRoundFloat(secondsSum, 3)
		}
		if usageRuns > 0 {
			row.requests, row.totalTokens = requestsSum, tokensSum
		}
		rows = append(rows, row)
	}
	var baseRow *viewExamRow
	if baselineName != nil {
		for _, row := range rows {
			if viewEqual(row.object, baselineName) {
				baseRow = row
				break
			}
		}
	}
	var baseAgg any
	if results != nil && baseRow != nil {
		baseAgg = baseRow.aggregate
	}
	baseMissing := baseRow != nil && baseRow.hasMissing
	for _, row := range rows {
		if results == nil || baselineName == nil || viewEqual(row.object, baselineName) || row.aggregate == nil || baseAgg == nil {
			continue
		}
		delta := viewRoundFloat(viewFloatVal(row.aggregate)-viewFloatVal(baseAgg), 6)
		if delta == 0 {
			delta = 0
		}
		approx := row.hasMissing || baseMissing
		row.delta = delta
		row.deltaApprox = approx
		row.deltaText = viewFormatDelta(delta, approx)
	}
	return &viewExamComparison{baseline: baselineName, rows: rows}
}

func viewComparisonHeaders(start map[string]any) []string {
	settings := viewMap(start["settings"])
	aggName := any(viewDash)
	if settings != nil {
		if v, ok := settings["aggregate"]; ok {
			aggName = v
		} else {
			aggName = viewDash
		}
	}
	headers := []string{"对象", "版本", "模型", "汇总（" + viewPyStr(aggName) + "）", "相对基线"}
	headers = append(headers, viewStringList(start["tasks"])...)
	headers = append(headers, "耗时", "请求数", "Token")
	return headers
}

// Evidence comparison helpers mirrored from evidence.py.
type viewEvidenceCell struct {
	rows    []map[string]any
	count   int
	mean    float64
	min     float64
	max     float64
	missing int
	sources []any
}

func viewEvidenceEligible(row map[string]any) bool {
	if !viewEqual(row["area"], "dev") || (!viewEqual(row["pool"], "dev") && !viewEqual(row["pool"], "baseline")) {
		return false
	}
	if !viewEqual(row["status"], "finished") {
		return false
	}
	if viewTruthy(row["shortened"]) {
		return false
	}
	if modelAllowed, ok := row["model_allowed"]; ok && !viewTruthy(modelAllowed) {
		return false
	}
	invalid := viewMap(row["invalid"])
	verdict := ""
	if invalid != nil {
		verdict = viewString(invalid["verdict"])
	}
	if verdict != "valid" && verdict != "no_condition" {
		return false
	}
	if !viewTruthy(row["condition_id"]) || !viewTruthy(row["harness_hash"]) {
		return false
	}
	return true
}

func viewEvidenceHistory(entries []viewEntry) []map[string]any {
	order := []*viewLatestItem{}
	byKey := map[string]*viewLatestItem{}
	for i := range entries {
		e := &entries[i]
		d := e.Data
		if e.Kind != "run_started" && e.Kind != "run_aborted" && e.Kind != "run_finished" {
			continue
		}
		if !viewEqual(d["area"], "dev") || (!viewEqual(d["pool"], "dev") && !viewEqual(d["pool"], "baseline")) {
			continue
		}
		area := viewString(d["area"])
		run := viewString(d["run"])
		key := area + "\x00" + run
		copied := make(map[string]any, len(d)+1)
		for k, v := range d {
			copied[k] = v
		}
		copied["status"] = e.Kind[4:]
		if item, ok := byKey[key]; ok {
			item.entry = &viewEntry{Seq: e.Seq, Time: e.Time, Kind: e.Kind, Data: copied}
		} else {
			item := &viewLatestItem{area: area, ident: run, entry: &viewEntry{Seq: e.Seq, Time: e.Time, Kind: e.Kind, Data: copied}}
			byKey[key] = item
			order = append(order, item)
		}
	}
	out := make([]map[string]any, 0, len(order))
	for _, item := range order {
		out = append(out, item.entry.Data)
	}
	return out
}

func viewBuildEvidenceCell(rows []map[string]any) *viewEvidenceCell {
	scores := make([]float64, 0, len(rows))
	missing := 0
	sources := []any{}
	for _, row := range rows {
		var value any = row["score"]
		if value == nil {
			value = row["failure_score"]
			missing++
		}
		scores = append(scores, viewFloatVal(value))
		sources = append(sources, map[string]any{"area": row["area"], "run": row["run"]})
	}
	lo, hi := math.Inf(1), math.Inf(-1)
	sum := 0.0
	for _, s := range scores {
		sum += s
		if s < lo {
			lo = s
		}
		if s > hi {
			hi = s
		}
	}
	return &viewEvidenceCell{rows: rows, count: len(rows), mean: sum / float64(len(rows)), min: lo, max: hi, missing: missing, sources: sources}
}

type viewEvidencePairTask struct {
	left, right *viewEvidenceCell
	delta       float64
	conditionID string
}

type viewEvidencePair struct {
	left, right string
	common      int
	leftMean    any
	rightMean   any
	delta       any
	tasks       map[string]*viewEvidencePairTask
	unverified  []string
	regressions []string
}

func viewEvidenceCompare(rows []map[string]any, left, right string) *viewEvidencePair {
	type groupKey struct{ condition, version, hash string }
	groups := map[string]map[groupKey][]map[string]any{}
	tasks := map[string]bool{}
	for _, row := range rows {
		version := viewString(row["version"])
		if (version != left && version != right) || !viewEqual(row["area"], "dev") {
			continue
		}
		task := viewString(row["task"])
		tasks[task] = true
		if !viewEvidenceEligible(row) {
			continue
		}
		key := groupKey{viewString(row["condition_id"]), version, viewString(row["harness_hash"])}
		if groups[task] == nil {
			groups[task] = map[groupKey][]map[string]any{}
		}
		groups[task][key] = append(groups[task][key], row)
	}
	pairs := map[string]*viewEvidencePairTask{}
	a, b := map[string]float64{}, map[string]float64{}
	taskNames := make([]string, 0, len(groups))
	for task := range groups {
		taskNames = append(taskNames, task)
	}
	sort.Strings(taskNames)
	for _, task := range taskNames {
		byKey := groups[task]
		type match struct{ x, y groupKey }
		matches := []match{}
		for x := range byKey {
			if x.version != left {
				continue
			}
			for y := range byKey {
				if y.version == right && x.condition == y.condition && x.hash != y.hash {
					matches = append(matches, match{x, y})
				}
			}
		}
		if len(matches) != 1 {
			continue
		}
		x, y := matches[0].x, matches[0].y
		first := viewBuildEvidenceCell(byKey[x])
		second := viewBuildEvidenceCell(byKey[y])
		a[task], b[task] = first.mean, second.mean
		pairs[task] = &viewEvidencePairTask{left: first, right: second, delta: second.mean - first.mean, conditionID: x.condition}
	}
	allTasks := make([]string, 0, len(tasks))
	for task := range tasks {
		allTasks = append(allTasks, task)
	}
	sort.Strings(allTasks)
	common := []string{}
	for task := range a {
		if _, ok := b[task]; ok {
			common = append(common, task)
		}
	}
	sort.Strings(common)
	pair := &viewEvidencePair{left: left, right: right, common: len(common), tasks: pairs}
	if len(common) > 0 {
		sumA, sumB := 0.0, 0.0
		for _, task := range common {
			sumA += a[task]
			sumB += b[task]
		}
		lm, rm := sumA/float64(len(common)), sumB/float64(len(common))
		pair.leftMean, pair.rightMean, pair.delta = lm, rm, rm-lm
	}
	unverified := []string{}
	for _, task := range allTasks {
		if _, ok := pairs[task]; !ok {
			unverified = append(unverified, task)
		}
	}
	pair.unverified = unverified
	regressions := []string{}
	taskKeys := make([]string, 0, len(pairs))
	for task := range pairs {
		taskKeys = append(taskKeys, task)
	}
	sort.Strings(taskKeys)
	for _, task := range taskKeys {
		if b[task] < a[task] {
			regressions = append(regressions, task)
		}
	}
	pair.regressions = regressions
	return pair
}

type viewVersionDiffLimits struct {
	textBytes    int
	diffLines    int
	treeEntries  int
	compareChunk int
	hashChars    int
	digestBytes  int
}

var viewVersionLimits = viewVersionDiffLimits{
	textBytes:    64 * 1024,
	diffLines:    120,
	treeEntries:  4096,
	compareChunk: 128 * 1024,
	hashChars:    12,
	digestBytes:  4 * 1024 * 1024,
}

type viewSignature struct {
	kind string
	size int64
	exec bool
	link string
}

func viewVersionMeta(root, name string) map[string]any {
	path, err := viewPath(root, "harness", "versions", name+".json")
	if err != nil {
		return map[string]any{}
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return map[string]any{}
	}
	file, err := os.Open(path)
	if err != nil {
		return map[string]any{}
	}
	raw, err := io.ReadAll(io.LimitReader(file, int64(viewVersionLimits.textBytes)+1))
	file.Close()
	if err != nil || len(raw) > viewVersionLimits.textBytes {
		return map[string]any{}
	}
	decoded, err := identity.Decode(raw)
	if err != nil {
		return map[string]any{}
	}
	meta := viewMap(viewNormalize(decoded))
	if meta == nil || !viewEqual(meta["version"], name) {
		return map[string]any{}
	}
	return meta
}

func viewVersionFiles(folder string) (map[string]os.FileInfo, error) {
	todo := []string{folder}
	files := map[string]os.FileInfo{}
	count := 0
	for len(todo) > 0 {
		parent := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		relParent, err := filepath.Rel(folder, parent)
		if err != nil {
			return nil, err
		}
		var parts []string
		if relParent != "." {
			parts = strings.Split(filepath.ToSlash(relParent), "/")
		}
		checked, err := viewPath(folder, parts...)
		if err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(checked)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			count++
			if count > viewVersionLimits.treeEntries {
				return nil, errors.New("目录过大，未比较")
			}
			child := filepath.Join(parent, entry.Name())
			info, err := os.Lstat(child)
			if err != nil {
				return nil, err
			}
			if info.IsDir() {
				todo = append(todo, child)
			} else {
				rel, err := filepath.Rel(folder, child)
				if err != nil {
					return nil, err
				}
				files[filepath.ToSlash(rel)] = info
			}
		}
	}
	return files, nil
}

func viewVersionEqual(old, new string) (bool, error) {
	a, err := os.Open(old)
	if err != nil {
		return false, err
	}
	defer a.Close()
	b, err := os.Open(new)
	if err != nil {
		return false, err
	}
	defer b.Close()
	bufA := make([]byte, viewVersionLimits.compareChunk)
	bufB := make([]byte, viewVersionLimits.compareChunk)
	for {
		na, errA := io.ReadFull(a, bufA)
		if errA != nil && errA != io.EOF && errA != io.ErrUnexpectedEOF {
			return false, errA
		}
		nb, errB := io.ReadFull(b, bufB)
		if errB != nil && errB != io.EOF && errB != io.ErrUnexpectedEOF {
			return false, errB
		}
		if na != nb || !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false, nil
		}
		if errA != nil || errB != nil {
			return true, nil
		}
	}
}

func viewVersionText(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, int64(viewVersionLimits.textBytes)+1))
	if err != nil {
		return "", err
	}
	if len(raw) > viewVersionLimits.textBytes {
		return "", errors.New("文件过大")
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return "", errors.New("二进制文件")
	}
	if !utf8.Valid(raw) {
		return "", errors.New("二进制文件或非 UTF-8 文本")
	}
	return string(raw), nil
}

func viewVersionPatch(before, after, oldLabel, newLabel string) string {
	patchLines := viewUnifiedDiff(viewSplitLines(before), viewSplitLines(after), oldLabel, newLabel)
	lines := []string{}
	omitted := 0
	for _, line := range patchLines {
		if len(lines) < viewVersionLimits.diffLines {
			kind := "dc"
			if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") || strings.HasPrefix(line, "@@") {
				kind = "dh"
			} else if strings.HasPrefix(line, "+") {
				kind = "da"
			} else if strings.HasPrefix(line, "-") {
				kind = "dd"
			}
			lines = append(lines, `<span class="`+kind+`">`+viewEscape(line)+`</span>`)
		} else {
			omitted++
		}
	}
	if omitted > 0 {
		lines = append(lines, fmt.Sprintf(`<span class="dh">… 已省略 %d 行</span>`, omitted))
	}
	if len(lines) == 0 {
		return ""
	}
	return `<pre class="diff">` + strings.Join(lines, "") + `</pre>`
}

func viewVersionFileChange(old, new, rel string, a, b os.FileInfo) string {
	label, tone := "修改", ""
	if a == nil {
		label, tone = "新增", "good"
	} else if b == nil {
		label, tone = "删除", "bad"
	}
	sizes := "— → —"
	if a != nil && b != nil {
		sizes = fmt.Sprintf("%d B → %d B", a.Size(), b.Size())
	} else if a != nil {
		sizes = fmt.Sprintf("%d B → —", a.Size())
	} else if b != nil {
		sizes = fmt.Sprintf("— → %d B", b.Size())
	}
	detail, skip := "", false
	func() {
		existing := []os.FileInfo{}
		if a != nil {
			existing = append(existing, a)
		}
		if b != nil {
			existing = append(existing, b)
		}
		isLink := false
		allRegular := true
		for _, info := range existing {
			if info.Mode()&os.ModeSymlink != 0 {
				isLink = true
			}
			if !info.Mode().IsRegular() {
				allRegular = false
			}
		}
		if isLink {
			targets := []any{nil, nil}
			for i, pair := range []struct {
				folder string
				info   os.FileInfo
			}{{old, a}, {new, b}} {
				if pair.info != nil && pair.info.Mode()&os.ModeSymlink != 0 {
					parent := filepath.Dir(rel)
					var parts []string
					if parent != "." {
						parts = strings.Split(filepath.ToSlash(parent), "/")
					}
					parentPath, err := viewPath(pair.folder, parts...)
					if err != nil {
						detail = `<p class="hint">` + viewEscape(err.Error()) + `</p>`
						return
					}
					target, err := os.Readlink(filepath.Join(parentPath, filepath.Base(rel)))
					if err != nil {
						detail = `<p class="hint">` + viewEscape(err.Error()) + `</p>`
						return
					}
					targets[i] = target
				}
			}
			if viewEqual(targets[0], targets[1]) {
				skip = true
				return
			}
			parts := make([]string, 2)
			for i, t := range targets {
				if t == nil {
					parts[i] = viewDash
				} else {
					parts[i] = viewEscape(t)
				}
			}
			detail = `<p class="hint">符号链接（未跟随）: ` + strings.Join(parts, " → ") + `</p>`
			return
		}
		if !allRegular {
			detail = `<p class="hint">特殊文件，未比较内容</p>`
			return
		}
		var pa, pb string
		var hasA, hasB bool
		if a != nil {
			var err error
			var parts []string
			parts = strings.Split(filepath.ToSlash(rel), "/")
			pa, err = viewPath(old, parts...)
			if err != nil {
				detail = `<p class="hint">` + viewEscape(err.Error()) + `</p>`
				return
			}
			hasA = true
		}
		if b != nil {
			var err error
			var parts []string
			parts = strings.Split(filepath.ToSlash(rel), "/")
			pb, err = viewPath(new, parts...)
			if err != nil {
				detail = `<p class="hint">` + viewEscape(err.Error()) + `</p>`
				return
			}
			hasB = true
		}
		if hasA && hasB && a.Size() == b.Size() {
			equal, err := viewVersionEqual(pa, pb)
			if err != nil {
				detail = `<p class="hint">` + viewEscape(err.Error()) + `</p>`
				return
			}
			if equal {
				if (a.Mode().Perm()&0111 != 0) == (b.Mode().Perm()&0111 != 0) {
					skip = true
					return
				}
				detail = `<p class="hint">可执行权限变化</p>`
				return
			}
		}
		tooBig := false
		for _, info := range existing {
			if info.Size() > int64(viewVersionLimits.textBytes) {
				tooBig = true
			}
		}
		if tooBig {
			detail = `<p class="hint">文件过大，未展开差异</p>`
			return
		}
		before, after := "", ""
		if hasA {
			text, err := viewVersionText(pa)
			if err != nil {
				detail = `<p class="hint">` + viewEscape(err.Error()) + `</p>`
				return
			}
			before = text
		}
		if hasB {
			text, err := viewVersionText(pb)
			if err != nil {
				detail = `<p class="hint">` + viewEscape(err.Error()) + `</p>`
				return
			}
			after = text
		}
		if hasB {
			oldLabel := "/dev/null"
			if hasA {
				oldLabel = filepath.Base(old) + "/" + filepath.ToSlash(rel)
			}
			newLabel := filepath.Base(new) + "/" + filepath.ToSlash(rel)
			detail = viewVersionPatch(before, after, oldLabel, newLabel)
		}
	}()
	if skip {
		return ""
	}
	return `<li><div class="fhead">` + viewPill(label, tone, "") + `<code>` + viewEscape(rel) + `</code>` +
		`<span class="fsize">` + sizes + `</span></div>` + detail + `</li>`
}

func viewVersionDiff(old, new string) string {
	before, err := viewVersionFiles(old)
	if err != nil {
		return `<p class="hint">无法比较版本目录：` + viewEscape(err.Error()) + `</p>`
	}
	after, err := viewVersionFiles(new)
	if err != nil {
		return `<p class="hint">无法比较版本目录：` + viewEscape(err.Error()) + `</p>`
	}
	names := make([]string, 0, len(before)+len(after))
	for name := range before {
		names = append(names, name)
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var b strings.Builder
	for _, rel := range names {
		b.WriteString(viewVersionFileChange(old, new, rel, before[rel], after[rel]))
	}
	if b.Len() == 0 {
		return `<p class="hint">无文件变化</p>`
	}
	return `<ul class="files">` + b.String() + `</ul>`
}

func viewVersionManifest(folder string) string {
	manifest, err := viewPath(folder, "MANIFEST.md")
	if err == nil {
		info, statErr := os.Lstat(manifest)
		if statErr == nil && info.Mode().IsRegular() {
			text, readErr := viewVersionText(manifest)
			if readErr != nil {
				return `<p class="hint">MANIFEST.md：` + viewEscape(readErr.Error()) + fmt.Sprintf(" (%d B)</p>", info.Size())
			}
			return `<h4>MANIFEST.md</h4><pre class="doc">` + viewEscape(text) + `</pre>`
		}
	}
	return `<p class="hint">MANIFEST.md 缺失或不可读</p>`
}

func viewVersionSignature(folder string) (map[string]viewSignature, bool) {
	files, err := viewVersionFiles(folder)
	if err != nil {
		return nil, false
	}
	out := map[string]viewSignature{}
	for rel, info := range files {
		if info.Mode()&os.ModeSymlink != 0 {
			parent := filepath.Dir(rel)
			var parts []string
			if parent != "." {
				parts = strings.Split(filepath.ToSlash(parent), "/")
			}
			parentPath, err := viewPath(folder, parts...)
			if err != nil {
				return nil, false
			}
			target, err := os.Readlink(filepath.Join(parentPath, filepath.Base(rel)))
			if err != nil {
				return nil, false
			}
			out[rel] = viewSignature{kind: "link", link: target}
		} else if info.Mode().IsRegular() {
			out[rel] = viewSignature{kind: "file", size: info.Size(), exec: info.Mode().Perm()&0111 != 0}
		} else {
			out[rel] = viewSignature{kind: "special"}
		}
	}
	return out, true
}

type viewDigestEntry struct {
	data []byte
	bad  *struct{}
}

type viewDigests struct {
	cache map[string]*viewDigestEntry
}

func (d *viewDigests) of(folder, rel string) *viewDigestEntry {
	key := folder + "\x00" + rel
	if entry, ok := d.cache[key]; ok {
		return entry
	}
	entry := &viewDigestEntry{}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	path, err := viewPath(folder, parts...)
	if err == nil {
		var file *os.File
		file, err = os.Open(path)
		if err == nil {
			digest := sha256.New()
			buf := make([]byte, viewVersionLimits.compareChunk)
			for {
				n, readErr := file.Read(buf)
				if n > 0 {
					digest.Write(buf[:n])
				}
				if readErr == io.EOF {
					break
				}
				if readErr != nil {
					err = readErr
					break
				}
			}
			file.Close()
			if err == nil {
				entry.data = digest.Sum(nil)
			}
		}
	}
	if err != nil {
		entry.bad = &struct{}{}
	}
	d.cache[key] = entry
	return entry
}

func viewVersionDistance(old string, a map[string]viewSignature, new string, b map[string]viewSignature, digests *viewDigests) (int, bool) {
	count, exact := 0, true
	names := map[string]bool{}
	for rel := range a {
		names[rel] = true
	}
	for rel := range b {
		names[rel] = true
	}
	for rel := range names {
		x, okA := a[rel]
		y, okB := b[rel]
		if !okA || !okB || x != y {
			count++
			continue
		}
		if x.kind == "file" {
			if x.size > int64(viewVersionLimits.digestBytes) {
				exact = false
			} else {
				dx, dy := digests.of(old, rel), digests.of(new, rel)
				if dx.bad != nil || dy.bad != nil {
					if dx != dy {
						count++
					}
				} else if !bytes.Equal(dx.data, dy.data) {
					count++
				}
			}
		}
	}
	return count, exact
}

type viewBaseInfo struct {
	base     string
	distance *int
	exact    bool
}

func viewVersionBases(names []string, folders map[string]string) map[string]viewBaseInfo {
	signatures := map[string]map[string]viewSignature{}
	for _, name := range names {
		if folder, ok := folders[name]; ok && folder != "" {
			if sig, ok := viewVersionSignature(folder); ok {
				signatures[name] = sig
			}
		}
	}
	digests := &viewDigests{cache: map[string]*viewDigestEntry{}}
	out := map[string]viewBaseInfo{}
	for i := 1; i < len(names); i++ {
		name := names[i]
		var best *viewBaseInfo
		if signatures[name] != nil {
			for _, other := range names[:i] {
				if signatures[other] == nil {
					continue
				}
				distance, exact := viewVersionDistance(folders[other], signatures[other], folders[name], signatures[name], digests)
				if best == nil || distance <= *best.distance {
					value := distance
					best = &viewBaseInfo{base: other, distance: &value, exact: exact}
				}
			}
		}
		if best != nil {
			out[name] = *best
		} else {
			out[name] = viewBaseInfo{base: names[i-1], distance: nil, exact: true}
		}
	}
	return out
}

func viewVersionCards(root string, entries []viewEntry, names, tasks []string, cells map[string][]viewCellItem, means map[string]viewVersionMean, delivered string) string {
	saved := map[string]map[string]any{}
	checked := map[string][]string{}
	designated := map[string]bool{}
	last, hasLast := "", false
	for _, e := range entries {
		data := e.Data
		if data == nil {
			continue
		}
		name, ok := data["version"].(string)
		if !ok {
			continue
		}
		switch e.Kind {
		case "harness_saved":
			copied := map[string]any{}
			for k, v := range data {
				copied[k] = v
			}
			if _, exists := copied["created"]; !exists {
				copied["created"] = e.Time
			}
			saved[name] = copied
		case "delivery_designated":
			designated[name] = true
			last, hasLast = name, true
		case "delivery_checked":
			text := "未知"
			if outcome, ok := data["outcome"]; ok && viewTruthy(outcome) {
				text = viewPyStr(outcome)
			}
			if problems := viewList(data["problems"]); len(problems) > 0 {
				parts := make([]string, len(problems))
				for i, p := range problems {
					parts[i] = viewPyStr(p)
				}
				text += ": " + strings.Join(parts, "; ")
			}
			checked[name] = append(checked[name], text)
		}
	}
	folders := map[string]string{}
	metas := map[string]map[string]any{}
	for _, name := range names {
		meta := saved[name]
		if meta == nil {
			meta = map[string]any{}
		}
		if viewVersionName.MatchString(name) {
			if len(meta) == 0 {
				meta = viewVersionMeta(root, name)
			}
			candidate, err := viewPath(root, "harness", "versions", name)
			if err == nil {
				if info, statErr := os.Lstat(candidate); statErr == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
					folders[name] = candidate
				}
			}
		}
		metas[name] = meta
	}
	bases := viewVersionBases(names, folders)
	cards := []string{}
	for i, name := range names {
		meta := metas[name]
		folder := folders[name]
		hashText := viewDash
		if h, ok := meta["hash"]; ok && viewTruthy(h) {
			hashText = viewPyStr(h)
		}
		runes := []rune(hashText)
		if len(runes) > viewVersionLimits.hashChars {
			runes = runes[:viewVersionLimits.hashChars]
		}
		chips := []string{viewPill(string(runes), "mono", "短哈希")}
		if hasLast && last == name {
			chips = append(chips, viewPill("最后提名", "accent", ""))
		} else if designated[name] {
			chips = append(chips, viewPill("曾提名", "", ""))
		}
		for _, text := range checked[name] {
			tone := "bad"
			if text == "passed" {
				tone = "good"
			}
			chips = append(chips, viewPill("交付检查："+text, tone, ""))
		}
		if name == delivered {
			chips = append(chips, viewPill("✓ 交付版本", "good", ""))
		}
		if len(tasks) <= 3 {
			for _, task := range tasks {
				if mean, ok := viewCellMean(cells[viewCellKey(task, name)]); ok {
					chips = append(chips, viewPill(task+" "+viewNum(mean), "", ""))
				}
			}
		} else if m, ok := means[name]; ok {
			chips = append(chips, viewPill(fmt.Sprintf("练习平均 %s（%d/%d 题）", viewNum(m.mean), m.count, len(tasks)), "", ""))
		}
		body := ""
		if folder != "" {
			body = viewVersionManifest(folder)
		} else {
			body = `<p class="hint">版本目录缺失或不可读</p>`
		}
		if i > 0 {
			base := bases[name]
			other := folders[base.base]
			if base.distance == nil {
				why := "无法按文件内容推断最接近的早期版本（版本目录缺失、过大或不可读），这里退回与上一编号 " + base.base + " 比较。系统不记录版本之间的派生关系。"
				body += `<h4>` + viewEscape(base.base) + ` → ` + viewEscape(name) + `</h4><p class="hint">` + viewEscape(why) + `</p>`
			} else {
				countText := fmt.Sprintf("%d 个文件不同", *base.distance)
				if !base.exact {
					countText = fmt.Sprintf("至少 %d 个文件不同；超过 %d MiB 的同大小文件在推断时未读内容", *base.distance, viewVersionLimits.digestBytes/(1<<20))
				}
				why := fmt.Sprintf("对比基准 %s：按文件内容推断的最接近的早期版本（%s）。系统不记录版本之间的派生关系。", base.base, countText)
				jumped := base.base != names[i-1]
				label := "最接近 " + base.base
				if jumped {
					label += "（不是上一编号）"
				}
				tone := ""
				if jumped {
					tone = "accent"
				}
				chips = append(chips, viewPill(label, tone, why))
				body += `<h4>` + viewEscape(base.base) + ` → ` + viewEscape(name) + `</h4><p class="hint">` + viewEscape(why) + `</p>`
			}
			if other != "" && folder != "" {
				body += viewVersionDiff(other, folder)
			} else {
				body += `<p class="hint">缺少目录，无法比较</p>`
			}
		}
		tone := ""
		if name == delivered {
			tone = " delivered"
		} else if designated[name] {
			tone = " named"
		}
		note := viewDash
		if v, ok := meta["note"]; ok && viewTruthy(v) {
			note = viewPyStr(v)
		}
		created := any(nil)
		if v, ok := meta["created"]; ok && viewTruthy(v) {
			created = v
		}
		cards = append(cards, fmt.Sprintf(`<details class="ver%s" id="ver-%s"><summary><span class="vname">%s</span><span class="vnote">%s</span><span class="vtime">%s</span><span class="vmeta">%s</span></summary><div class="vbody">%s</div></details>`,
			tone, viewEscape(name), viewEscape(name), viewEscape(note), viewEscape(viewWhen(created)), strings.Join(chips, ""), body))
	}
	button := `<button type="button" id="expand" class="btn js-only">全部展开</button>`
	if len(names) == 0 {
		button = `<p class="hint">尚无保存的版本。</p>`
	}
	return `<section id="versions"><h2>版本</h2>` +
		`<p class="lead">版本号是首次保存的先后顺序，时间为 UTC。系统不记录版本之间的派生关系：开发 agent 可以接着上一版改，也可以把旧版本拿回来另起一支。每个版本展开后的差异，是与按文件内容推断的最接近的早期版本相比。</p>` +
		button + `<div class="tl">` + strings.Join(cards, "") + `</div></section>`
}

func viewWhen(v any) string {
	if s, ok := v.(string); ok && viewUTCTime.MatchString(s) {
		return s[:10] + " " + s[11:19]
	}
	if v == nil {
		return viewDash
	}
	return viewPyStr(v)
}

type viewCellItem struct {
	label  string
	text   string
	number any
	status string
}

type viewVersionMean struct {
	mean  float64
	count int
}

func viewCellKey(task, version string) string {
	return task + "\x00" + version
}

func viewCellMean(items []viewCellItem) (float64, bool) {
	sum, count := 0.0, 0
	for _, item := range items {
		if item.number != nil {
			if value, ok := viewFloat(item.number); ok {
				sum += value
				count++
			}
		}
	}
	if count == 0 {
		return 0, false
	}
	return sum / float64(count), true
}

func viewScale(values []float64) (float64, float64) {
	if len(values) == 0 {
		return 0.0, 1.0
	}
	lo, hi := values[0], values[0]
	for _, v := range values[1:] {
		if v < lo {
			lo = v
		}
		if v > hi {
			hi = v
		}
	}
	if 0 <= lo && hi <= 1 {
		return 0.0, 1.0
	}
	if lo > 0 {
		lo = 0.0
	}
	if hi > lo {
		return lo, hi
	}
	return lo, lo + 1.0
}

func viewPracticeCells(root string, tasks []string, spec map[string]any, runs *viewLatestSet) map[string][]viewCellItem {
	cells := map[string][]viewCellItem{}
	for _, item := range runs.order {
		e := item.entry
		d := e.Data
		task := viewString(d["task"])
		if !slices.Contains(tasks, task) {
			continue
		}
		area := item.area
		if first := strings.Split(area, "/")[0]; first == "exam" || first == "side" {
			continue
		}
		baseline := viewEqual(d["pool"], "baseline")
		version := viewString(d["version"])
		if baseline {
			version = "v0"
		}
		label := item.ident
		if baseline {
			label = "基线 baseline · " + item.ident
		} else if area != "dev" {
			label = area + "/" + item.ident
		}
		result := viewResult(root, spec, e, "run")
		number := result.number
		pool := "dev"
		if v, ok := d["pool"]; ok {
			pool = viewPyStr(v)
		}
		if area != "dev" || (pool != "baseline" && pool != "dev") {
			number = nil
		} else if viewTruthy(d["condition_id"]) {
			number = nil
			row := make(map[string]any, len(d)+1)
			for k, v := range d {
				row[k] = v
			}
			if len(e.Kind) >= 4 {
				row["status"] = e.Kind[4:]
			}
			if viewEvidenceEligible(row) {
				number = d["score"]
				if number == nil {
					number = d["failure_score"]
					result.text += fmt.Sprintf(" (按缺分规则计 %s)", viewPyStr(number))
				}
			} else if viewTruthy(d["shortened"]) {
				result.text += " (缩短时限，不计入比较)"
			}
		}
		key := viewCellKey(task, version)
		cells[key] = append(cells[key], viewCellItem{label: label, text: result.text, number: number, status: result.status})
	}
	return cells
}

func viewVersionMeans(tasks, names []string, cells map[string][]viewCellItem) map[string]viewVersionMean {
	out := map[string]viewVersionMean{}
	for _, version := range names {
		perTask := []float64{}
		for _, task := range tasks {
			if mean, ok := viewCellMean(cells[viewCellKey(task, version)]); ok {
				perTask = append(perTask, mean)
			}
		}
		if len(perTask) > 0 {
			sum := 0.0
			for _, m := range perTask {
				sum += m
			}
			out[version] = viewVersionMean{mean: sum / float64(len(perTask)), count: len(perTask)}
		}
	}
	return out
}

type viewTrendPoint struct {
	i int
	v string
	m float64
	n int
}

func viewTrend(names []string, means map[string]viewVersionMean, total int, delivered string) string {
	points := []viewTrendPoint{}
	for i, v := range names {
		if m, ok := means[v]; ok {
			points = append(points, viewTrendPoint{i, v, m.mean, m.count})
		}
	}
	if len(points) < 2 {
		return `<p class="hint">有练习分数的版本不足两个，暂不画走势。</p>`
	}
	values := make([]float64, len(points))
	for i, p := range points {
		values[i] = p.m
	}
	lo, hi := viewScale(values)
	width, height, left, right, top, bottom := 760.0, 230.0, 46.0, 26.0, 26.0, 36.0
	span := float64(len(names) - 1)
	if span < 1 {
		span = 1
	}
	x := func(i int) float64 {
		return left + (width-left-right)*float64(i)/span
	}
	y := func(value float64) float64 {
		return top + (height-top-bottom)*(1-(value-lo)/(hi-lo))
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf(`<div class="chartbox"><svg class="chart" viewBox="0 0 %d %d" role="img" aria-label="各版本练习平均分走势，数据同下方热力格">`, int(width), int(height)))
	for _, tick := range []float64{lo, (lo + hi) / 2, hi} {
		yy := y(tick)
		b.WriteString(fmt.Sprintf(`<line class="ch-grid" x1="%d" x2="%d" y1="%.1f" y2="%.1f"/><text class="ch-axis" x="%d" y="%.1f" text-anchor="end">%s</text>`,
			int(left), int(width-right), yy, yy, int(left-8), yy+4, viewEscape(viewNum(tick))))
	}
	step := int(math.Ceil(float64(len(names)) / 14))
	if step < 1 {
		step = 1
	}
	for i, v := range names {
		if i%step == 0 || (i == len(names)-1 && i%step > step/2) {
			b.WriteString(fmt.Sprintf(`<text class="ch-axis" x="%.1f" y="%d" text-anchor="middle">%s</text>`,
				x(i), int(height-12), viewEscape(v)))
		}
	}
	pointsText := make([]string, len(points))
	for i, p := range points {
		pointsText[i] = fmt.Sprintf("%.1f,%.1f", x(p.i), y(p.m))
	}
	b.WriteString(`<polyline class="ch-line" points="` + strings.Join(pointsText, " ") + `"/>`)
	best := points[0]
	for _, p := range points[1:] {
		if p.m > best.m {
			best = p
		}
	}
	for _, p := range points {
		tip := fmt.Sprintf("%s · 练习平均 %s · 有分数的题 %d/%d", p.v, viewNum(p.m), p.n, total)
		part := ""
		if p.n < total {
			part = " part"
		}
		b.WriteString(fmt.Sprintf(`<g data-tip="%s"><title>%s</title><circle class="ch-hit" cx="%.1f" cy="%.1f" r="13"/><circle class="ch-dot%s" cx="%.1f" cy="%.1f" r="5"/></g>`,
			viewEscape(tip), viewEscape(tip), x(p.i), y(p.m), part, x(p.i), y(p.m)))
		labels := []string{}
		if p.i == best.i && p.v == best.v {
			labels = append(labels, viewNum(p.m))
		}
		if delivered != "" && p.v == delivered {
			labels = append(labels, "交付")
		}
		if len(labels) > 0 {
			for l, r := 0, len(labels)-1; l < r; l, r = l+1, r-1 {
				labels[l], labels[r] = labels[r], labels[l]
			}
			anchor := "middle"
			if x(p.i) > width-70 {
				anchor = "end"
			} else if x(p.i) < left+30 {
				anchor = "start"
			}
			b.WriteString(fmt.Sprintf(`<text class="ch-lab" x="%.1f" y="%.1f" text-anchor="%s">%s</text>`,
				x(p.i), y(p.m)-12, anchor, viewEscape(strings.Join(labels, " · "))))
		}
	}
	b.WriteString(`</svg></div>`)
	return b.String()
}

func viewPractice(tasks, names []string, cells map[string][]viewCellItem, means map[string]viewVersionMean, scoringRows [][]any, delivered string, history []map[string]any) string {
	var b strings.Builder
	b.WriteString(`<section id="practice"><h2>练习题</h2><p class="lead">开发 agent 能看到的只有这些练习题的分数。考题不在这里。</p>`)
	values := []float64{}
	for _, task := range tasks {
		for _, version := range names {
			if mean, ok := viewCellMean(cells[viewCellKey(task, version)]); ok {
				values = append(values, mean)
			}
		}
	}
	if len(history) > 0 {
		rows := [][]any{}
		for _, version := range names {
			if version == "v0" {
				continue
			}
			pair := viewEvidenceCompare(history, "v0", version)
			scores := "不可比较"
			deltaText := viewDash
			if pair.delta != nil {
				scores = fmt.Sprintf("%.2f → %.2f", viewFloatVal(pair.leftMean), viewFloatVal(pair.rightMean))
				deltaText = fmt.Sprintf("%+.2f", viewFloatVal(pair.delta))
			}
			regParts := []string{}
			for _, tid := range pair.regressions {
				if p, ok := pair.tasks[tid]; ok {
					regParts = append(regParts, fmt.Sprintf("%s %+.2f", tid, p.delta))
				}
			}
			regressions := viewDash
			if len(regParts) > 0 {
				regressions = strings.Join(regParts, ", ")
			}
			unverifiedSet := map[string]bool{}
			for _, task := range tasks {
				unverifiedSet[task] = true
			}
			for tid := range pair.tasks {
				delete(unverifiedSet, tid)
			}
			unverified := make([]string, 0, len(unverifiedSet))
			for task := range unverifiedSet {
				unverified = append(unverified, task)
			}
			sort.Strings(unverified)
			unverifiedText := viewDash
			if len(unverified) > 0 {
				unverifiedText = strings.Join(unverified, ", ")
			}
			rows = append(rows, []any{version, fmt.Sprintf("共同覆盖 %d/%d", pair.common, len(tasks)), scores, deltaText, regressions, unverifiedText})
		}
		if len(rows) > 0 {
			b.WriteString(`<h3>与初始版本同条件比较</h3>`)
			b.WriteString(viewTable([]string{"版本", "练习题", "共同题均分", "变化", "退步", "未验证"}, rows, nil, nil, nil, nil))
		}
		missingCondition := false
		for _, row := range history {
			if !viewTruthy(row["condition_id"]) {
				missingCondition = true
				break
			}
		}
		if missingCondition {
			b.WriteString(`<p class="hint">历史运行缺少条件记录，仅展示原始成绩，不计入同条件比较。</p>`)
		}
	}
	hasCells := false
	for _, items := range cells {
		if len(items) > 0 {
			hasCells = true
			break
		}
	}
	if len(tasks) == 0 {
		b.WriteString(`<p class="hint">记录里没有练习题划分。</p>`)
	} else if !hasCells {
		b.WriteString(`<p class="hint">尚无练习运行。</p>`)
	}
	if len(values) > 0 {
		b.WriteString(`<h3>各版本练习平均分</h3><div class="card">`)
		b.WriteString(viewTrend(names, means, len(tasks), delivered))
		b.WriteString(`<p class="hint">横轴是版本的保存顺序，不是派生关系。纵轴是该版本在有分数的练习题上的平均分；空心点表示它只在部分练习题上有分数。</p></div>`)
	}
	if len(tasks) > 0 && hasCells {
		lo, hi := viewScale(values)
		head := strings.Builder{}
		for _, version := range names {
			head.WriteString(`<th><a href="#ver-` + viewEscape(version) + `">` + viewEscape(version) + `</a>`)
			if delivered != "" && version == delivered {
				head.WriteString(`<i class=dot></i>`)
			}
			head.WriteString(`</th>`)
		}
		var body strings.Builder
		for _, task := range tasks {
			body.WriteString(`<tr><th scope="row">` + viewEscape(task) + `</th>`)
			for _, version := range names {
				items := cells[viewCellKey(task, version)]
				tips := make([]string, len(items))
				for i, item := range items {
					tips[i] = item.label + "：" + item.text
				}
				tip := strings.Join(tips, "\n")
				if mean, ok := viewCellMean(items); ok {
					level := int((mean - lo) / (hi - lo) * 5)
					if level > 4 {
						level = 4
					}
					if level < 0 {
						level = 0
					}
					count := ""
					if len(items) > 1 {
						count = fmt.Sprintf(`<small>×%d</small>`, len(items))
					}
					body.WriteString(fmt.Sprintf(`<td><span class="hc h%d" data-tip="%s" title="%s">%s%s</span></td>`,
						level, viewEscape(tip), viewEscape(tip), viewEscape(viewNum(mean)), count))
				} else if len(items) > 0 {
					word := "无分"
					switch items[len(items)-1].status {
					case "running":
						word = "进行中"
					case "aborted":
						word = "中止"
					case "invalid":
						word = "无效"
					}
					body.WriteString(fmt.Sprintf(`<td><span class="hc flag" data-tip="%s" title="%s">%s</span></td>`,
						viewEscape(tip), viewEscape(tip), word))
				} else {
					body.WriteString(`<td><span class="hc none">·</span></td>`)
				}
			}
			body.WriteString(`</tr>`)
		}
		b.WriteString(`<h3>题目 × 版本</h3><div class="scroll"><table class="heat"><thead><tr><th>题目</th>` + head.String() +
			`</tr></thead><tbody>` + body.String() + `</tbody></table></div>`)
		deliveredLegend := ""
		if delivered != "" && slices.Contains(names, delivered) {
			deliveredLegend = "带圆点的列是交付版本。"
		}
		b.WriteString(`<p class="hint legend">分数低 <span class="hc h0"></span><span class="hc h1"></span><span class="hc h2"></span><span class="hc h3"></span><span class="hc h4"></span> 高（` +
			viewEscape(viewNum(lo)) + ` – ` + viewEscape(viewNum(hi)) + `）。格内是该版本在该题上有效运行分数的平均，×n 是运行次数；“无效”“中止”“无分”的运行不计入平均。` +
			deliveredLegend + `</p>`)
		detailRows := [][]any{}
		for _, task := range tasks {
			row := []any{task}
			for _, version := range names {
				items := cells[viewCellKey(task, version)]
				parts := make([]string, len(items))
				for i, item := range items {
					parts[i] = item.label + "：" + item.text
				}
				text := strings.Join(parts, "\n")
				if text == "" {
					text = viewDash
				}
				row = append(row, text)
			}
			detailRows = append(detailRows, row)
		}
		headers := append([]string{"题目 / 版本"}, names...)
		mid := make([]int, len(names))
		for i := range names {
			mid[i] = i + 1
		}
		b.WriteString(`<details class="fold"><summary>逐次运行明细</summary>`)
		b.WriteString(viewTable(headers, detailRows, nil, []int{0}, nil, mid))
		b.WriteString(`</details>`)
	}
	b.WriteString(`<h3>单独判卷</h3><p class="hint">这些分数来自对产物目录的单独判卷，不是某个已保存版本的实跑结果。</p>`)
	if len(scoringRows) > 0 {
		b.WriteString(viewTable([]string{"标识", "记录时间（UTC）", "题目", "来源", "分数"}, scoringRows, nil, []int{0, 1}, nil, nil))
	} else {
		b.WriteString(`<p class="hint">尚无单独判卷。</p>`)
	}
	b.WriteString(`</section>`)
	return b.String()
}

func viewExamCards(s *viewSitting) string {
	start, comp := s.start, s.comp
	tasks := viewStringList(start["tasks"])
	vals := []float64{}
	for _, row := range comp.rows {
		for _, value := range row.tasks {
			if value == nil {
				continue
			}
			if f, ok := viewFloat(value); ok {
				vals = append(vals, f)
			}
		}
	}
	lo, hi := viewScale(vals)
	var b strings.Builder
	b.WriteString(`<div class="objs">`)
	for _, row := range comp.rows {
		name := row.object
		var bars strings.Builder
		for _, task := range tasks {
			score, exists := row.tasks[task]
			if !exists {
				score = nil
			}
			var ratio *float64
			if score != nil {
				value := (viewFloatVal(score) - lo) / (hi - lo)
				ratio = &value
			}
			tip := fmt.Sprintf("%s · %s：%s", name, task, viewFormatScore(score))
			tone := "muted"
			if name == "delivered" {
				tone = ""
			}
			meter := viewMeterTone(ratio, tone)
			if meter == "" {
				zero := 0.0
				meter = viewMeterTone(&zero, "")
			}
			bars.WriteString(fmt.Sprintf(`<div class="mrow" data-tip="%s" title="%s"><span class="mname">%s</span><span class="mval">%s</span>%s</div>`,
				viewEscape(tip), viewEscape(tip), viewEscape(task), viewEscape(viewFormatScore(score)), meter))
		}
		cost := []string{}
		if row.finishedRuns > 0 {
			cost = append(cost, "耗时 "+viewDurationText(row.seconds, viewDash))
		}
		if row.usageRuns > 0 {
			cost = append(cost, fmt.Sprintf("请求 %s · Token %s", viewCompact(row.requests), viewCompact(row.totalTokens)))
		}
		lead := ""
		if name == "delivered" {
			lead = " main"
		}
		delta := viewDeltaPill(row)
		if delta == "" {
			label := "无差值"
			if viewEqual(name, comp.baseline) {
				label = "作为基线"
			}
			delta = viewPill(label, "", "")
		}
		ohead := ""
		if _, ok := viewObjectNames[name]; ok {
			ohead += viewPill(name, "mono", "")
		}
		ohead += viewPill(viewPyStr(row.version), "", "")
		modelTone := ""
		modelText := "模型禁用"
		if row.model {
			modelText, modelTone = "模型允许", ""
		} else {
			modelTone = "warn"
		}
		ohead += viewPill(modelText, modelTone, "")
		costText := "尚无已结束的运行"
		if len(cost) > 0 {
			costText = strings.Join(cost, " · ")
		}
		b.WriteString(fmt.Sprintf(`<div class="obj%s"><div class="oname">%s</div><div class="tvalue">%s</div><div class="trow">%s</div><div class="mlist">%s</div><div class="ofoot"><div class="ohead">%s</div><div class="tsub">%s</div></div></div>`,
			lead, viewEscape(viewObjectName(name)), viewEscape(viewFormatScore(row.aggregate)), delta, bars.String(), ohead, viewEscape(costText)))
	}
	b.WriteString(`</div>`)
	return b.String()
}

func viewObjectName(name string) string {
	if v, ok := viewObjectNames[name]; ok {
		return v
	}
	return name
}

func viewExams(sittings *viewSittings) string {
	var b strings.Builder
	b.WriteString(`<section id="exam"><h2>考试</h2><p class="lead">在保留考题上对交付版和对比对象同条件运行；汇总分是考试结束时记录的官方数字。</p>`)
	if len(sittings.sittings) == 0 {
		b.WriteString(`<p class="hint">尚未开始考试。</p>`)
	}
	for _, sitting := range sittings.sittings {
		start, comp := sitting.start, sitting.comp
		settings := viewMap(start["settings"])
		if settings == nil {
			settings = map[string]any{}
		}
		aggregate := any(viewDash)
		if v, ok := settings["aggregate"]; ok {
			aggregate = v
		}
		repeats := any(viewDash)
		if v, ok := settings["repeats"]; ok {
			repeats = v
		}
		b.WriteString(fmt.Sprintf(`<h3>%s · %s</h3><p class="hint">汇总方式 %s，每题重复 %s 次；每题的条形是该对象在该题上各次分数按同一方式汇总的结果。</p>`,
			viewEscape(sitting.id), sitting.status, viewEscape(aggregate), viewEscape(repeats)))
		if be := viewMap(start["backend"]); be != nil && be["isolation"] == "same-user-test" {
			b.WriteString(`<p class="warn">未隔离（同用户测试，非盲考）</p>`)
		}
		b.WriteString(viewExamCards(sitting))
		cells := map[string][]string{}
		tasks := viewStringList(start["tasks"])
		for _, d := range sitting.rows {
			value := d["score"]
			finished := sittings.runEntries[viewRunKey{viewString(d["area"]), viewString(d["run"])}]
			var errVal any
			if finished != nil {
				if usage := viewMap(finished.Data["usage"]); usage != nil {
					errVal = usage["upstream_errors"]
				}
			}
			errPart := ""
			if n, ok := errVal.(int64); ok && n > 0 {
				errPart = fmt.Sprintf(" · 上游错误 %d", n)
			}
			valueText := viewDash
			if value != nil {
				valueText = viewPyStr(value)
			}
			text := fmt.Sprintf("第 %s 次 / 尝试 %s：%s（%s）%s", viewPyStr(d["repeat"]), viewPyStr(d["attempt"]), valueText, viewString(d["outcome"]), errPart)
			key := viewString(d["object"]) + "\x00" + viewString(d["task"])
			cells[key] = append(cells[key], text)
		}
		rows := [][]any{}
		for _, crow := range comp.rows {
			row := []any{crow.object, crow.version}
			if crow.model {
				row = append(row, "允许")
			} else {
				row = append(row, "禁用")
			}
			row = append(row, crow.aggregate, crow.deltaText)
			for _, task := range tasks {
				parts := cells[crow.object+"\x00"+task]
				if len(parts) == 0 {
					row = append(row, "尚无记录")
				} else {
					row = append(row, strings.Join(parts, "\n"))
				}
			}
			dur := any(viewDash)
			if crow.finishedRuns > 0 {
				dur = viewDurationText(crow.seconds, viewDash)
			}
			reqs := any(viewDash)
			toks := any(viewDash)
			if crow.usageRuns > 0 {
				reqs, toks = crow.requests, crow.totalTokens
			}
			row = append(row, dur, reqs, toks)
			rows = append(rows, row)
		}
		headers := viewComparisonHeaders(start)
		num := []int{3, 4, len(headers) - 2, len(headers) - 1}
		nowrap := []int{0, 1, 2, len(headers) - 3}
		wide := []int{}
		for j := 5; j < len(headers)-3; j++ {
			wide = append(wide, j)
		}
		b.WriteString(`<h4>完整明细</h4>`)
		b.WriteString(viewTable(headers, rows, num, nowrap, wide, nil))
		if comp.baseline == nil {
			b.WriteString(`<p class="hint">本次考试没有基线对象。</p>`)
		}
		for _, crow := range comp.rows {
			if crow.deltaApprox {
				b.WriteString(`<p class="hint">注：带 * 的差值表示参与对比的一方存在无正式分或无效缺失的运行。</p>`)
				break
			}
		}
	}
	if len(sittings.side) > 0 {
		rows := [][]any{}
		for _, d := range sittings.side {
			model := "允许"
			if allowed, ok := d["model_allowed"]; ok && !viewTruthy(allowed) {
				model = "禁用"
			}
			rows = append(rows, []any{d["version"], d["task"], d["attempt"], d["run"], model, d["outcome"], d["score"]})
		}
		b.WriteString(`<h3>旁测（side_run，不是考试）</h3>`)
		b.WriteString(viewTable([]string{"版本", "题目", "尝试", "运行", "模型", "结果", "分数"}, rows, nil, nil, nil, nil))
	}
	b.WriteString(`</section>`)
	return b.String()
}

func viewCostSection(costs *viewCosts) string {
	var b strings.Builder
	b.WriteString(`<section id="costs"><h2>花费</h2><p class="lead">只计总记录中已结算的请求和 token，不重复计入请求日志。</p>`)
	charts := []string{}
	for _, pair := range []struct{ key, title string }{{"requests", "请求数"}, {"total_tokens", "Token 总数"}} {
		top := 0.0
		for _, pool := range costs.order {
			if u := costs.pools[pool]; u != nil {
				if f, ok := viewFloat(u[pair.key]); ok && f > top {
					top = f
				}
			}
		}
		if top == 0 {
			continue
		}
		var bars strings.Builder
		for _, pool := range costs.order {
			u := costs.pools[pool]
			if u == nil || !viewTruthy(u[pair.key]) {
				continue
			}
			name := pool
			if n, ok := viewPoolNames[pool]; ok {
				name = n
			}
			tip := fmt.Sprintf("%s · %s：%s", name, pair.title, viewPyStr(u[pair.key]))
			ratio := viewFloatVal(u[pair.key]) / top
			bars.WriteString(fmt.Sprintf(`<div class="mrow" data-tip="%s" title="%s"><span class="mname">%s</span><span class="mval">%s</span>%s</div>`,
				viewEscape(tip), viewEscape(tip), viewEscape(name), viewEscape(viewCompact(u[pair.key])), viewMeterTone(&ratio, "")))
		}
		charts = append(charts, `<div class="card"><div class="tlabel">`+pair.title+`（按用途）</div><div class="mlist">`+bars.String()+`</div></div>`)
	}
	if len(charts) > 0 {
		b.WriteString(`<div class="pair">` + strings.Join(charts, "") + `</div>`)
	}
	rows := [][]any{}
	for _, pool := range costs.order {
		u := costs.pools[pool]
		name := pool
		if n, ok := viewPoolNames[pool]; ok {
			name = n
		}
		row := []any{name}
		for _, k := range viewCounters {
			row = append(row, u[k])
		}
		rows = append(rows, row)
	}
	headers := append([]string{"用途"}, viewCounters...)
	num := make([]int, len(viewCounters))
	for i := range viewCounters {
		num[i] = i + 1
	}
	b.WriteString(viewTable(headers, rows, num, nil, nil, nil))
	b.WriteString(`</section>`)
	return b.String()
}

func viewWhere(root string, entries []viewEntry) string {
	type item struct {
		area, run string
		data      map[string]any
	}
	items := []*item{}
	byKey := map[string]*item{}
	for _, e := range entries {
		d := e.Data
		if !viewTruthy(d["area"]) || !viewTruthy(d["run"]) {
			continue
		}
		area, run := viewString(d["area"]), viewString(d["run"])
		key := area + "\x00" + run
		target := byKey[key]
		if target == nil {
			target = &item{area: area, run: run, data: map[string]any{}}
			byKey[key] = target
			items = append(items, target)
		}
		for k, v := range d {
			target.data[k] = v
		}
	}
	rows := [][]any{}
	for _, item := range items {
		text := root + "/" + item.area + "/runs/" + item.run
		exists := false
		if path, err := viewPath(root, item.area, "runs", item.run); err == nil {
			if info, err := os.Lstat(path); err == nil && info.IsDir() {
				exists = true
			}
		}
		var where any
		if exists {
			where = viewRaw(`<code class="path">` + viewEscape(text) + `</code><button type="button" class="copy js-only" data-copy="` + viewEscape(text) + `">复制</button>`)
		} else {
			where = text + "：" + viewMissing
		}
		model := "允许"
		if allowed, ok := item.data["model_allowed"]; ok && !viewTruthy(allowed) {
			model = "禁用"
		}
		rows = append(rows, []any{item.data["task"], item.data["version"], model, where})
	}
	var b strings.Builder
	b.WriteString(`<section id="runs"><h2>运行记录</h2><h3>去哪里看</h3><p class="lead">用 Harbor 跑题的场景，每次运行的 Harbor 记录在运行目录的 <code>out/harbor</code> 下，可用 Harbor 查看器浏览：<code>harbor view &lt;运行目录&gt;/out/harbor</code>。查看器的“summarize”功能会往它打开的目录里写文件，而运行目录在状态目录内；要用这个功能，先把该目录复制到别处再打开。</p>`)
	if len(rows) > 0 {
		open := ""
		if len(rows) <= 40 {
			open = " open"
		}
		b.WriteString(fmt.Sprintf(`<details class="fold"%s><summary>全部运行目录（%d）</summary>`, open, len(rows)))
		b.WriteString(`<input id="runfilter" class="js-only filter" type="search" placeholder="按题目、版本或路径筛选" aria-label="筛选运行目录">`)
		b.WriteString(viewTable([]string{"题目", "版本", "模型", "运行目录"}, rows, nil, []int{1, 2}, nil, nil))
		b.WriteString(`</details>`)
	} else {
		b.WriteString(`<p class="hint">尚无运行。</p>`)
	}
	b.WriteString(`</section>`)
	return b.String()
}

func viewPill(text, tone, tip string) string {
	extra := ""
	if tip != "" {
		extra = ` title="` + viewEscape(tip) + `"`
	}
	return `<span class="pill ` + tone + `"` + extra + `>` + viewEscape(text) + `</span>`
}

func viewMeterTone(ratio *float64, tone string) string {
	if ratio == nil {
		return ""
	}
	value := *ratio
	if value < 0 {
		value = 0
	}
	if value > 1 {
		value = 1
	}
	return fmt.Sprintf(`<span class="meter %s"><i style="width:%.1f%%"></i></span>`, tone, value*100)
}

func viewMeterAuto(ratio *float64) string {
	if ratio == nil {
		return ""
	}
	tone := ""
	if *ratio >= 1 {
		tone = "bad"
	} else if *ratio >= 0.8 {
		tone = "warn"
	}
	return viewMeterTone(ratio, tone)
}

func viewTile(label, value, sub, extra string) string {
	return `<div class="tile"><div class="tlabel">` + viewEscape(label) + `</div><div class="tvalue">` + value +
		`</div>` + extra + `<div class="tsub">` + sub + `</div></div>`
}

func viewDeltaPill(row *viewExamRow) string {
	if row.delta == nil {
		return ""
	}
	delta := viewFloatVal(row.delta)
	tone, icon := "", "＝"
	if delta > 0 {
		tone, icon = "good", "▲"
	} else if delta < 0 {
		tone, icon = "bad", "▼"
	}
	return viewPill(icon+" "+row.deltaText+" 相对基线", tone, "")
}

func viewTiles(dev *viewDevState, delivery *viewDelivery, sittings *viewSittings, names []string, runs *viewLatestSet, scorings *viewLatestSet) string {
	examTile := ""
	if len(sittings.sittings) == 0 {
		examTile = viewTile("考试结果", viewDash, "尚未开始考试", "")
	} else {
		s := sittings.sittings[len(sittings.sittings)-1]
		var lead *viewExamRow
		for _, row := range s.comp.rows {
			if row.object == "delivered" {
				lead = row
				break
			}
		}
		if lead == nil && len(s.comp.rows) > 0 {
			lead = s.comp.rows[0]
		}
		var base *viewExamRow
		for _, row := range s.comp.rows {
			if viewEqual(row.object, s.comp.baseline) {
				base = row
				break
			}
		}
		if lead == nil || lead.aggregate == nil {
			sub := fmt.Sprintf("考试 %s %s；汇总分在考试结束时记录", viewEscape(s.id), viewEscape(s.status))
			examTile = viewTile("考试结果", viewDash, sub, "")
		} else {
			sub := fmt.Sprintf("%s %s 的汇总分", viewEscape(viewObjectName(lead.object)), viewEscape(lead.version))
			if base != nil && base != lead {
				sub += fmt.Sprintf(" · 基线 %s：%s", viewEscape(base.version), viewEscape(viewFormatScore(base.aggregate)))
			}
			sub += fmt.Sprintf(" · %s %s", viewEscape(s.id), viewEscape(s.status))
			extra := `<div class="trow">` + viewDeltaPill(lead) + `</div>`
			examTile = viewTile("考试结果", viewEscape(viewFormatScore(lead.aggregate)), sub, extra)
		}
	}
	deliveryTile := ""
	if delivery.accepted != nil {
		d := delivery.accepted
		hashVal := any(viewDash)
		if v, ok := d["hash"]; ok && viewTruthy(v) {
			hashVal = v
		}
		hash := []rune(viewPyStr(hashVal))
		if len(hash) > viewVersionLimits.hashChars {
			hash = hash[:viewVersionLimits.hashChars]
		}
		sub := `哈希 <code>` + viewEscape(string(hash)) + `</code>`
		extra := `<div class="trow">` + viewPill("✓ 交付检查通过", "good", "") + `</div>`
		deliveryTile = viewTile("交付版本", viewEscape(d["version"]), sub, extra)
	} else if delivery.named != nil {
		version := delivery.named.Data["version"]
		note := ""
		if delivery.checked == nil {
			note = viewPill("已提名，尚未做交付检查", "warn", "")
		} else {
			note = viewPill("✕ 交付检查："+viewPyStr(delivery.checked.Data["outcome"]), "bad", "")
		}
		extra := `<div class="trow">` + note + `</div>`
		deliveryTile = viewTile("交付版本", viewEscape(version), "最后提名的版本；通过交付检查后才算交付", extra)
	} else {
		deliveryTile = viewTile("交付版本", viewDash, "尚未提名交付版本", "")
	}
	meters := []string{}
	for i, row := range dev.usage {
		if i >= 2 {
			break
		}
		label := row.label
		text := ""
		var ratio *float64
		if strings.HasPrefix(label, "开发时间") {
			text = viewDurationText(row.value, viewDash)
			if row.cap != nil {
				text += " / " + viewDurationText(row.cap, viewDash)
			} else {
				text += " / 不限"
			}
			label = "时间"
		} else {
			text = viewCompact(row.value) + " / "
			if row.cap != nil {
				text += viewCompact(row.cap)
			} else {
				text += "不限"
			}
			if label == "requests" {
				label = "请求"
			}
		}
		if capVal, ok := viewFloat(row.cap); ok && viewTruthy(row.cap) && capVal != 0 {
			r := viewFloatVal(row.value) / capVal
			ratio = &r
		}
		meter := viewMeterAuto(ratio)
		if meter == "" {
			zero := 0.0
			meter = viewMeterAuto(&zero)
		}
		meters = append(meters, `<div class="mrow"><span>`+viewEscape(label)+`</span><span class="mval">`+viewEscape(text)+`</span>`+meter+`</div>`)
	}
	count := len(dev.finished) + len(dev.sessions)
	liveNote := ""
	if len(dev.sessions) > 0 {
		liveNote = "，其中 1 次按记录仍在进行"
	}
	usageTile := `<div class="tile"><div class="tlabel">开发用量</div><div class="mlist">` + strings.Join(meters, "") +
		`</div><div class="tsub">开发会话 ` + strconv.Itoa(count) + ` 次` + liveNote + `</div></div>`
	devRuns := 0
	baselineRuns := 0
	for _, item := range runs.order {
		if item.area == "dev" {
			devRuns++
			if viewEqual(item.entry.Data["pool"], "baseline") {
				baselineRuns++
			}
		}
	}
	sizeTile := viewTile("保存的版本", strconv.Itoa(len(names)),
		fmt.Sprintf("练习运行 %d 次（其中基线 %d 次）· 单独判卷 %d 次", devRuns, baselineRuns, len(scorings.order)), "")
	return `<div class="tiles">` + examTile + deliveryTile + usageTile + sizeTile + `</div>`
}

func viewStatus(dev *viewDevState, delivery *viewDelivery, sittings *viewSittings, names []string) (string, string) {
	ops := map[string]bool{}
	for _, item := range dev.pending.order {
		ops[item.op] = true
	}
	if ops["exam"] {
		return "考试进行中", "live"
	}
	if ops["dev_session"] {
		return "开发会话进行中", "live"
	}
	if len(ops) > 0 {
		return "有操作进行中", "live"
	}
	if len(sittings.sittings) > 0 {
		last := sittings.sittings[len(sittings.sittings)-1]
		tone := "warn"
		if last.end != nil {
			tone = "good"
		}
		return fmt.Sprintf("考试 %s %s", viewPyStr(last.id), last.status), tone
	}
	if delivery.accepted != nil {
		return fmt.Sprintf("已交付 %s，尚未考试", viewPyStr(delivery.accepted["version"])), "good"
	}
	if delivery.named != nil {
		return fmt.Sprintf("已提名 %s，尚未通过交付检查", viewPyStr(delivery.named.Data["version"])), "warn"
	}
	if len(dev.finished) > 0 || len(names) > 1 {
		return "开发过，尚未提名交付", ""
	}
	return "尚未开始开发", ""
}

func viewHeader(root string, entries []viewEntry, config, split map[string]any, now time.Time, statusLabel, statusTone string) string {
	base := filepath.Base(root)
	name := base
	if base == "state" && filepath.Base(filepath.Dir(root)) != "" {
		name = filepath.Base(filepath.Dir(root))
	}
	chips := []string{viewPill(statusLabel, statusTone, "")}
	models := viewMap(config["models"])
	for _, pair := range [][2]string{{"做题模型", "solver"}, {"开发模型", "developer"}} {
		if models != nil && viewTruthy(models[pair[1]]) {
			chips = append(chips, viewPill(pair[0]+" "+viewPyStr(models[pair[1]]), "", ""))
		}
	}
	if split != nil && len(split) > 0 {
		chips = append(chips, viewPill(fmt.Sprintf("练习题 %d 道 · 考题 %d 道", len(viewList(split["practice"])), len(viewList(split["exam"]))), "", ""))
	}
	nowText := viewWhen(now.UTC().Format("2006-01-02T15:04:05+00:00"))
	lastText := viewWhen(nil)
	if len(entries) > 0 {
		lastText = viewWhen(entries[len(entries)-1].Time)
	}
	return `<header class="top"><div class="eyebrow">开发进展 · 只读快照</div><h1>` + viewEscape(name) + `</h1><div class="chips">` +
		strings.Join(chips, "") + `</div><p class="meta">状态目录：<code>` + viewEscape(root) + `</code><br>生成时间（UTC）：` +
		viewEscape(nowText) + `。总记录：` + strconv.Itoa(len(entries)) + ` 条；最后一条（UTC）：` + viewEscape(lastText) + `。</p></header>`
}

func viewOverview(root string, entries []viewEntry, dev *viewDevState, delivery *viewDelivery, sittings *viewSittings, names []string, runs *viewLatestSet, scorings *viewLatestSet, now time.Time, ledgerMissing bool) string {
	var b strings.Builder
	b.WriteString(`<section id="overview">`)
	b.WriteString(viewTiles(dev, delivery, sittings, names, runs, scorings))
	rows := [][]any{}
	for _, item := range dev.pending.order {
		d := item.entry.Data
		args := viewMap(d["args"])
		if args == nil {
			args = map[string]any{}
		}
		label := viewOperations[item.op].label
		if item.op == "op" {
			label += "：" + viewPyStr(d["op"])
		}
		identCell := item.ident
		if viewTruthy(item.area) {
			identCell = viewPyStr(item.area) + "/" + viewPyStr(item.ident)
		}
		var taskVal any
		if v, ok := d["task"]; ok {
			taskVal = v
		} else {
			taskVal = args["task"]
		}
		var versionVal any
		if v, ok := d["version"]; ok {
			versionVal = v
		} else {
			versionVal = args["version"]
		}
		elapsed := viewElapsed(item.entry.Time, now)
		var elapsedVal any
		if elapsed != nil {
			elapsedVal = *elapsed
		}
		rows = append(rows, []any{label, identCell, taskVal, versionVal, viewWhen(item.entry.Time), elapsedVal})
	}
	b.WriteString(`<h2>现在</h2>`)
	b.WriteString(`<p class="lead">` + viewEscape(viewLockText(root)) + `。这里只读文件文字，不测试锁；PID 存在不代表仍持有锁。</p>`)
	if ledgerMissing {
		b.WriteString(`<p class="note warn">ledger/ledger.jsonl：` + viewMissing + `</p>`)
	}
	b.WriteString(`<h3>正在进行</h3>`)
	if len(rows) > 0 {
		b.WriteString(`<div class="live">` + viewTable([]string{"操作", "标识", "题目", "版本", "开始（UTC）", "距今（秒）"}, rows, []int{5}, []int{0, 3, 4}, nil, nil) +
			`</div><p class="hint">这些操作只记录了开始、尚未记录结束；进程若已中断，它们会一直留在这里。</p>`)
	} else {
		b.WriteString(`<p class="hint">没有只记录了开始、尚未记录结束的操作。</p>`)
	}
	count := len(dev.finished) + len(dev.sessions)
	materials := 0
	for _, e := range entries {
		if e.Kind == "material_added" {
			materials++
		}
	}
	b.WriteString(fmt.Sprintf(`<h3>开发用量</h3><p class="hint">开发会话：%d 次；已结束 %d 次，共 %s 秒。材料添加：%d 次。</p>`,
		count, len(dev.finished), viewEscape(dev.finishedSeconds), materials))
	if dev.live != nil {
		b.WriteString(fmt.Sprintf(`<p class="hint">当前会话 %s 至今的请求数：%s。下表的用时包含本次会话的估算时间；用量包含已入账用量和请求日志中尚未结算的部分。</p>`,
			viewEscape(dev.live.session), viewEscape(dev.live.requests)))
	}
	usageRows := [][]any{}
	for _, row := range dev.usage {
		share := any(viewDash)
		if capVal, ok := viewFloat(row.cap); ok && viewTruthy(row.cap) && capVal != 0 {
			ratio := viewFloatVal(row.value) / capVal
			share = viewRaw(fmt.Sprintf(`<span class="share">%.1f%%</span>%s`, ratio*100, viewMeterAuto(&ratio)))
		}
		capCell := any("不限")
		if row.cap != nil {
			capCell = row.cap
		}
		usageRows = append(usageRows, []any{row.label, row.value, capCell, share})
	}
	b.WriteString(viewTable([]string{"开发用量", "已用", "上限", "已用比例"}, usageRows, []int{1, 2}, nil, nil, nil))
	b.WriteString(`</section>`)
	return b.String()
}

func viewTable(headers []string, rows [][]any, num, nowrap, wide, mid []int) string {
	has := func(list []int, i int) bool { return slices.Contains(list, i) }
	cell := func(tag string, i int, v any) string {
		name := ""
		if has(num, i) {
			name = "num"
		} else if has(nowrap, i) {
			name = "nw"
		} else if has(wide, i) {
			name = "wide"
		} else if has(mid, i) {
			name = "mid"
		}
		cls := ""
		if name != "" {
			cls = ` class="` + name + `"`
		}
		text := ""
		if raw, ok := v.(viewRaw); ok {
			text = string(raw)
		} else {
			text = viewEscape(v)
		}
		return `<` + tag + cls + `>` + text + `</` + tag + `>`
	}
	var b strings.Builder
	b.WriteString(`<div class="scroll"><table><thead><tr>`)
	for i, v := range headers {
		b.WriteString(cell("th", i, v))
	}
	b.WriteString(`</tr></thead><tbody>`)
	for _, row := range rows {
		b.WriteString(`<tr>`)
		for i, v := range row {
			b.WriteString(cell("td", i, v))
		}
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table></div>`)
	return b.String()
}

func viewRender(root string) (string, error) {
	entries, ledgerMissing, err := viewReadLedger(root)
	if err != nil {
		return "", err
	}
	config, split := map[string]any{}, map[string]any{}
	nameSet := map[string]bool{}
	for _, e := range entries {
		d := e.Data
		if e.Kind == "scenario" {
			if cfg, ok := d["config"]; ok {
				if m := viewMap(cfg); m != nil {
					config = m
				} else if cfg != nil {
					config = map[string]any{}
				} else {
					config = map[string]any{}
				}
			}
		} else if e.Kind == "split_locked" {
			if s := viewMap(d["split"]); s != nil {
				split = s
			} else {
				split = map[string]any{}
			}
		}
		if v, ok := d["version"]; ok && viewTruthy(v) {
			nameSet[viewPyStr(v)] = true
		}
	}
	versionsPath, pathErr := viewPath(root, "harness", "versions")
	if pathErr == nil {
		if info, statErr := os.Lstat(versionsPath); statErr == nil && info.IsDir() {
			if children, err := os.ReadDir(versionsPath); err == nil {
				for _, child := range children {
					if match := viewVersionFile.FindStringSubmatch(child.Name()); match != nil {
						nameSet[match[1]] = true
					}
				}
			}
		}
	}
	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if len(names[i]) != len(names[j]) {
			return len(names[i]) < len(names[j])
		}
		return names[i] < names[j]
	})
	now := time.Now().UTC()
	costs := viewBuildCosts(entries)
	spec := viewMap(config["score"])
	if spec == nil {
		spec = map[string]any{}
	}
	if len(split) == 0 {
		if s := viewMap(config["split"]); s != nil {
			split = s
		}
	}
	tasks := viewStringList(split["practice"])
	runs := viewLatest(entries, "run")
	scorings := viewLatest(entries, "score")
	dev := viewBuildDevState(root, entries, config, costs, now)
	delivery := viewDeliveryState(entries)
	sittings := viewBuildSittings(entries)
	cells := viewPracticeCells(root, tasks, spec, runs)
	means := viewVersionMeans(tasks, names, cells)
	delivered := ""
	if delivery.accepted != nil {
		delivered = viewString(delivery.accepted["version"])
	}
	scoringRows := [][]any{}
	for _, item := range scorings.order {
		e := item.entry
		scoringRows = append(scoringRows, []any{
			item.area + "/" + item.ident,
			viewWhen(e.Time),
			e.Data["task"],
			e.Data["source"],
			viewResult(root, spec, e, "score").text,
		})
	}
	navItems := [][2]string{{"overview", "概览"}, {"versions", "版本"}, {"practice", "练习题"}, {"exam", "考试"}, {"costs", "花费"}, {"runs", "运行记录"}}
	nav := strings.Builder{}
	for _, item := range navItems {
		nav.WriteString(`<a href="#` + item[0] + `">` + item[1] + `</a>`)
	}
	statusLabel, statusTone := viewStatus(dev, delivery, sittings, names)
	parts := []string{
		`<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">`,
		`<meta name="viewport" content="width=device-width,initial-scale=1">`,
		`<title>开发进展</title><style>` + viewStyle + `</style></head><body><div class="shell">`,
		`<aside class="side"><div class="brand">harness-builder<small>开发进展</small></div>`,
		`<nav class="nav">` + nav.String() + `</nav>`,
		`<button type="button" id="theme" class="btn js-only">切换深浅色</button></aside><main>`,
		viewHeader(root, entries, config, split, now, statusLabel, statusTone),
		viewOverview(root, entries, dev, delivery, sittings, names, runs, scorings, now, ledgerMissing),
		viewVersionCards(root, entries, names, tasks, cells, means, delivered),
		viewPractice(tasks, names, cells, means, scoringRows, delivered, viewEvidenceHistory(entries)),
		viewExams(sittings),
		viewCostSection(costs),
		viewWhere(root, entries),
		`<p class="foot">本页是生成时刻的只读快照，由 <code>hb-host view</code> 从状态目录的记录生成；不含外部资源，可直接离线打开。</p>`,
		`</main></div><script>` + viewScript + `</script></body></html>`,
	}
	return strings.Join(parts, "\n"), nil
}

func viewSplitLines(s string) []string {
	lines := []string{}
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if viewIsLineBreak(r) {
			lines = append(lines, s[start:i])
			i += size
			if r == '\r' && i < len(s) && s[i] == '\n' {
				i++
			}
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

func viewIsLineBreak(r rune) bool {
	switch r {
	case '\n', '\v', '\f', '\r', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
		return true
	}
	return false
}

type viewDiffMatch struct{ a, b, size int }

type viewDiffOpcode struct {
	tag            string
	i1, i2, j1, j2 int
}

type viewLineMatcher struct {
	a, b        []string
	b2j         map[string][]int
	matched     []viewDiffMatch
	haveMatched bool
	codes       []viewDiffOpcode
	haveCodes   bool
}

func viewNewLineMatcher(a, b []string) *viewLineMatcher {
	m := &viewLineMatcher{a: a, b: b, b2j: map[string][]int{}}
	for i, line := range b {
		m.b2j[line] = append(m.b2j[line], i)
	}
	if n := len(b); n >= 200 {
		ntest := n/100 + 1
		var popular []string
		for line, indexes := range m.b2j {
			if len(indexes) > ntest {
				popular = append(popular, line)
			}
		}
		for _, line := range popular {
			delete(m.b2j, line)
		}
	}
	return m
}

func (m *viewLineMatcher) findLongestMatch(alo, ahi, blo, bhi int) viewDiffMatch {
	besti, bestj, bestsize := alo, blo, 0
	j2len := map[int]int{}
	next := map[int]int{}
	for i := alo; i < ahi; i++ {
		clear(next)
		for _, j := range m.b2j[m.a[i]] {
			if j < blo {
				continue
			}
			if j >= bhi {
				break
			}
			k := j2len[j-1] + 1
			next[j] = k
			if k > bestsize {
				besti, bestj, bestsize = i-k+1, j-k+1, k
			}
		}
		j2len, next = next, j2len
	}
	for besti > alo && bestj > blo && m.a[besti-1] == m.b[bestj-1] {
		besti--
		bestj--
		bestsize++
	}
	for besti+bestsize < ahi && bestj+bestsize < bhi && m.a[besti+bestsize] == m.b[bestj+bestsize] {
		bestsize++
	}
	return viewDiffMatch{besti, bestj, bestsize}
}

func (m *viewLineMatcher) matchingBlocks() []viewDiffMatch {
	if m.haveMatched {
		return m.matched
	}
	la, lb := len(m.a), len(m.b)
	queue := [][4]int{{0, la, 0, lb}}
	blocks := []viewDiffMatch{}
	for len(queue) > 0 {
		q := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		alo, ahi, blo, bhi := q[0], q[1], q[2], q[3]
		x := m.findLongestMatch(alo, ahi, blo, bhi)
		if x.size > 0 {
			blocks = append(blocks, x)
			if alo < x.a && blo < x.b {
				queue = append(queue, [4]int{alo, x.a, blo, x.b})
			}
			if x.a+x.size < ahi && x.b+x.size < bhi {
				queue = append(queue, [4]int{x.a + x.size, ahi, x.b + x.size, bhi})
			}
		}
	}
	slices.SortFunc(blocks, func(x, y viewDiffMatch) int {
		if x.a != y.a {
			if x.a < y.a {
				return -1
			}
			return 1
		}
		if x.b != y.b {
			if x.b < y.b {
				return -1
			}
			return 1
		}
		if x.size != y.size {
			if x.size < y.size {
				return -1
			}
			return 1
		}
		return 0
	})
	adjacent := []viewDiffMatch{}
	i1, j1, k1 := 0, 0, 0
	for _, block := range blocks {
		i2, j2, k2 := block.a, block.b, block.size
		if i1+k1 == i2 && j1+k1 == j2 {
			k1 += k2
		} else {
			if k1 > 0 {
				adjacent = append(adjacent, viewDiffMatch{i1, j1, k1})
			}
			i1, j1, k1 = i2, j2, k2
		}
	}
	if k1 > 0 {
		adjacent = append(adjacent, viewDiffMatch{i1, j1, k1})
	}
	adjacent = append(adjacent, viewDiffMatch{la, lb, 0})
	m.matched, m.haveMatched = adjacent, true
	return m.matched
}

func (m *viewLineMatcher) opcodes() []viewDiffOpcode {
	if m.haveCodes {
		return m.codes
	}
	i, j := 0, 0
	out := []viewDiffOpcode{}
	for _, block := range m.matchingBlocks() {
		ai, bj, size := block.a, block.b, block.size
		tag := ""
		if i < ai && j < bj {
			tag = "replace"
		} else if i < ai {
			tag = "delete"
		} else if j < bj {
			tag = "insert"
		}
		if tag != "" {
			out = append(out, viewDiffOpcode{tag, i, ai, j, bj})
		}
		i, j = ai+size, bj+size
		if size > 0 {
			out = append(out, viewDiffOpcode{"equal", ai, i, bj, j})
		}
	}
	m.codes, m.haveCodes = out, true
	return m.codes
}

func (m *viewLineMatcher) groupedOpcodes(n int) [][]viewDiffOpcode {
	codes := slices.Clone(m.opcodes())
	if len(codes) == 0 {
		codes = []viewDiffOpcode{{"equal", 0, 1, 0, 1}}
	}
	if codes[0].tag == "equal" {
		c := codes[0]
		codes[0] = viewDiffOpcode{c.tag, max(c.i1, c.i2-n), c.i2, max(c.j1, c.j2-n), c.j2}
	}
	if last := len(codes) - 1; codes[last].tag == "equal" {
		c := codes[last]
		codes[last] = viewDiffOpcode{c.tag, c.i1, min(c.i2, c.i1+n), c.j1, min(c.j2, c.j1+n)}
	}
	nn := n + n
	groups := [][]viewDiffOpcode{}
	group := []viewDiffOpcode{}
	for _, c := range codes {
		tag, i1, i2, j1, j2 := c.tag, c.i1, c.i2, c.j1, c.j2
		if tag == "equal" && i2-i1 > nn {
			group = append(group, viewDiffOpcode{tag, i1, min(i2, i1+n), j1, min(j2, j1+n)})
			groups = append(groups, group)
			group = []viewDiffOpcode{}
			i1, j1 = max(i1, i2-n), max(j1, j2-n)
		}
		group = append(group, viewDiffOpcode{tag, i1, i2, j1, j2})
	}
	if len(group) > 0 && !(len(group) == 1 && group[0].tag == "equal") {
		groups = append(groups, group)
	}
	return groups
}

func viewFormatRangeUnified(start, stop int) string {
	beginning := start + 1
	length := stop - start
	if length == 1 {
		return strconv.Itoa(beginning)
	}
	if length == 0 {
		beginning--
	}
	return fmt.Sprintf("%d,%d", beginning, length)
}

func viewUnifiedDiff(a, b []string, oldLabel, newLabel string) []string {
	groups := viewNewLineMatcher(a, b).groupedOpcodes(3)
	if len(groups) == 0 {
		return nil
	}
	out := []string{}
	started := false
	for _, group := range groups {
		if !started {
			started = true
			out = append(out, "--- "+oldLabel, "+++ "+newLabel)
		}
		first, last := group[0], group[len(group)-1]
		out = append(out, "@@ -"+viewFormatRangeUnified(first.i1, last.i2)+" +"+viewFormatRangeUnified(first.j1, last.j2)+" @@")
		for _, op := range group {
			switch op.tag {
			case "equal":
				for _, line := range a[op.i1:op.i2] {
					out = append(out, " "+line)
				}
			case "replace":
				for _, line := range a[op.i1:op.i2] {
					out = append(out, "-"+line)
				}
				for _, line := range b[op.j1:op.j2] {
					out = append(out, "+"+line)
				}
			case "delete":
				for _, line := range a[op.i1:op.i2] {
					out = append(out, "-"+line)
				}
			case "insert":
				for _, line := range b[op.j1:op.j2] {
					out = append(out, "+"+line)
				}
			}
		}
	}
	return out
}

const viewStyle = `:root{color-scheme:light;--bg:#fff;--surface:#f8f9fa;--surface-2:#f0f4f9;--ink:#1f1f1f;--ink-2:#5f6368;--line:#e3e3e3;--accent:#0b57d0;--accent-soft:#d3e3fd;--good:#188038;--good-soft:#e6f4ea;--bad:#d93025;--bad-soft:#fce8e6;--warn:#b06000;--warn-soft:#fef7e0;--track:#e1e3e6;--muted:#9aa0a6;--h0:#b6d5f8;--h1:#84b9f3;--h2:#338ced;--h3:#1b64be;--h4:#0e3d7e;--hi-a:#1f1f1f;--hi-b:#1f1f1f;--hi-c:#fff}
@media (prefers-color-scheme:dark){:root:not([data-theme=light]){color-scheme:dark;--bg:#131314;--surface:#1e1f20;--surface-2:#282a2c;--ink:#e3e3e3;--ink-2:#9aa0a6;--line:#37393b;--accent:#a8c7fa;--accent-soft:#1f3760;--good:#81c995;--good-soft:#1b3a26;--bad:#f28b82;--bad-soft:#4a2320;--warn:#fdd663;--warn-soft:#3d3214;--track:#3c4043;--muted:#80868b;--h0:#0e3d7e;--h1:#1b64be;--h2:#338ced;--h3:#84b9f3;--h4:#b6d5f8;--hi-a:#fff;--hi-b:#131314;--hi-c:#131314}}
:root[data-theme=dark]{color-scheme:dark;--bg:#131314;--surface:#1e1f20;--surface-2:#282a2c;--ink:#e3e3e3;--ink-2:#9aa0a6;--line:#37393b;--accent:#a8c7fa;--accent-soft:#1f3760;--good:#81c995;--good-soft:#1b3a26;--bad:#f28b82;--bad-soft:#4a2320;--warn:#fdd663;--warn-soft:#3d3214;--track:#3c4043;--muted:#80868b;--h0:#0e3d7e;--h1:#1b64be;--h2:#338ced;--h3:#84b9f3;--h4:#b6d5f8;--hi-a:#fff;--hi-b:#131314;--hi-c:#131314}
body{--sans:"Google Sans Flex","Google Sans","Google Sans Text",system-ui,"PingFang SC","Microsoft YaHei",sans-serif;--mono:"Google Sans Mono",ui-monospace,Menlo,Consolas,monospace}
*{box-sizing:border-box}html{scroll-behavior:smooth;scroll-padding-top:28px}
body{margin:0;background:var(--bg);color:var(--ink);font:15px/1.6 var(--sans);-webkit-font-smoothing:antialiased}
code,pre{font-family:var(--mono);font-size:.87em}code{overflow-wrap:anywhere}a{color:inherit}
.shell{display:grid;grid-template-columns:232px minmax(0,1fr);min-height:100vh}
.side{position:sticky;top:0;height:100vh;padding:36px 16px 24px;display:flex;flex-direction:column;gap:28px;background:var(--surface)}
.brand{padding:0 16px;font-size:17px;letter-spacing:-.01em;white-space:nowrap}.brand small{display:block;color:var(--ink-2);font-size:12.5px}
.nav{display:flex;flex-direction:column;gap:2px;flex:1}
.nav a{padding:9px 16px;border-radius:999px;text-decoration:none;color:var(--ink-2);font-size:14px;white-space:nowrap}
.nav a:hover{background:var(--surface-2);color:var(--ink)}.nav a.on{background:var(--accent-soft);color:var(--ink)}
.btn{font:inherit;font-size:13px;color:var(--ink);background:transparent;border:1px solid var(--line);border-radius:999px;padding:6px 14px;cursor:pointer}.btn:hover{background:var(--surface-2)}
.js-only{display:none}.js .js-only{display:inline-block}
main{padding:60px clamp(20px,5vw,72px) 120px;max-width:1280px;width:100%}
.eyebrow{color:var(--ink-2);font-size:13.5px}
h1{font-size:clamp(34px,4.8vw,54px);line-height:1.08;font-weight:400;letter-spacing:-.028em;margin:6px 0 18px;overflow-wrap:anywhere}
h2{font-size:30px;line-height:1.2;font-weight:400;letter-spacing:-.02em;margin:0 0 8px}
h3{font-size:18px;font-weight:500;margin:36px 0 10px}h4{font-size:13.5px;font-weight:500;color:var(--ink-2);margin:22px 0 8px}
section{margin-top:84px}#overview{margin-top:36px}#overview h2{margin-top:64px}
p{margin:.5rem 0}.lead{color:var(--ink-2);max-width:76ch;margin:0 0 18px}.hint,.meta{color:var(--ink-2);font-size:13.5px}
.note.warn{color:var(--warn)}.chips,.trow,.vmeta,.ohead{display:flex;flex-wrap:wrap;gap:6px;align-items:center}
.pill{display:inline-flex;align-items:center;gap:6px;padding:3px 12px;border-radius:999px;font-size:12.5px;line-height:1.6;background:var(--surface-2);color:var(--ink);overflow-wrap:anywhere}
.pill.good{background:var(--good-soft);color:var(--good)}.pill.bad{background:var(--bad-soft);color:var(--bad)}
.pill.warn{background:var(--warn-soft);color:var(--warn)}.pill.accent{background:var(--accent-soft)}
.pill.mono{font-family:var(--mono);font-size:12px}.obj.main .pill:not(.good):not(.bad):not(.warn){background:var(--bg)}
.pill.live{background:var(--accent-soft)}.pill.live::before{content:"";width:8px;height:8px;border-radius:50%;background:var(--accent);animation:pulse 1.6s ease-in-out infinite}
@keyframes pulse{50%{opacity:.25}}@media (prefers-reduced-motion:reduce){.pill.live::before{animation:none}}
.tiles{display:grid;grid-template-columns:repeat(auto-fit,minmax(236px,1fr));gap:16px}
.tile,.obj,.card{background:var(--surface);border-radius:24px;padding:24px;min-width:0}
.tile,.obj{display:flex;flex-direction:column;gap:10px}
.tlabel{color:var(--ink-2);font-size:13.5px}.card>.tlabel{margin-bottom:14px}
.tvalue{font-size:52px;line-height:1.05;letter-spacing:-.035em;font-weight:400;overflow-wrap:anywhere}
.tsub{color:var(--ink-2);font-size:13px;margin-top:auto}
.mlist{display:flex;flex-direction:column;gap:12px;margin:4px 0}
.mrow{display:grid;grid-template-columns:minmax(0,1fr) auto;gap:4px 12px;font-size:13.5px;align-items:baseline}
.mrow .meter{grid-column:1/-1}.mname{overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.mval{font-variant-numeric:tabular-nums}
.meter{display:block;height:6px;min-width:72px;border-radius:999px;background:var(--track);overflow:hidden}
.meter i{display:block;height:100%;border-radius:999px;background:var(--accent)}
.meter.warn i{background:var(--warn)}.meter.bad i{background:var(--bad)}.meter.muted i{background:var(--muted)}
.scroll{overflow-x:auto;background:var(--surface);border-radius:20px;padding:6px 10px;margin:8px 0}
table{border-collapse:collapse;width:100%;font-size:14px}
th{text-align:left;font-weight:500;color:var(--ink-2);font-size:12.5px;padding:10px 14px;white-space:nowrap;border-bottom:1px solid var(--line)}
td{padding:11px 14px;border-bottom:1px solid var(--line);vertical-align:top;white-space:pre-line;overflow-wrap:break-word}
tbody tr:last-child td,tbody tr:last-child th{border-bottom:0}
td.num,th.num{text-align:right;font-variant-numeric:tabular-nums;white-space:nowrap}td.nw{white-space:nowrap}
td.wide{min-width:20em}td.mid{min-width:11em}
td .share{display:inline-block;min-width:4.5em;font-variant-numeric:tabular-nums}td .meter{display:inline-block;width:min(180px,40%);vertical-align:middle}
.live .scroll{background:var(--accent-soft)}
.pair{display:grid;grid-template-columns:repeat(auto-fit,minmax(280px,1fr));gap:16px;margin-bottom:16px}
.objs{display:grid;grid-template-columns:repeat(auto-fit,minmax(250px,1fr));gap:16px;margin:12px 0 4px}
.obj.main{background:var(--surface-2)}.oname{font-size:17px}.ofoot{margin-top:auto;padding-top:10px;display:flex;flex-direction:column;gap:10px}
.tl{margin:20px 0 0;padding:0 0 0 30px;position:relative}
.tl::before{content:"";position:absolute;left:9px;top:26px;bottom:26px;width:2px;background:var(--line)}
.ver{position:relative;background:var(--surface);border-radius:20px;margin:0 0 8px;scroll-margin-top:72px}
.ver::before{content:"";position:absolute;left:-27px;top:20px;width:10px;height:10px;border-radius:50%;background:var(--bg);border:2px solid var(--muted)}
.ver.named::before{border-color:var(--accent)}.ver.delivered::before{background:var(--accent);border-color:var(--accent)}
summary{cursor:pointer;list-style:none}summary::-webkit-details-marker{display:none}
.ver>summary{display:grid;grid-template-columns:auto minmax(0,1fr) auto;gap:6px 16px;padding:13px 22px;align-items:baseline;border-radius:20px}.ver>summary:hover{background:var(--surface-2)}
.vname{font-size:20px;letter-spacing:-.01em;min-width:2.6em}.vnote{overflow-wrap:anywhere}
.vtime{color:var(--ink-2);font-size:12.5px;white-space:nowrap}.vtime::after,.fold>summary::after{content:"⌄";display:inline-block;margin-left:10px;transition:transform .15s}
details[open]>summary .vtime::after,.fold[open]>summary::after{transform:rotate(180deg)}
.vmeta{grid-column:2/-1}.vbody{padding:0 22px 20px}
.fold{margin:12px 0}.fold>summary{display:inline-block;padding:7px 16px;border:1px solid var(--line);border-radius:999px;font-size:13.5px}.fold>summary:hover{background:var(--surface-2)}
pre{background:var(--bg);border-radius:14px;padding:14px 16px;margin:8px 0;overflow:auto;line-height:1.55;max-height:32rem}pre.doc{white-space:pre-wrap;overflow-wrap:anywhere}
.files{list-style:none;margin:0;padding:0}.files>li{margin:14px 0}.fhead{display:flex;flex-wrap:wrap;gap:8px;align-items:center;font-size:13.5px}.fsize{color:var(--ink-2);font-size:12.5px}
.diff span{display:block;padding:0 6px;border-radius:4px;min-height:1.55em}
.diff .da{background:var(--good-soft)}.diff .dd{background:var(--bad-soft)}.diff .dh{color:var(--ink-2)}
.heat{width:auto}.heat th,.heat td{border:0;padding:2px;text-align:center}.heat tbody th{text-align:left;padding-right:14px;color:var(--ink);font-size:13.5px}.heat th a{text-decoration:none}.heat th a:hover{text-decoration:underline}
.heat .dot{display:inline-block;width:6px;height:6px;border-radius:50%;background:var(--accent);margin-left:4px;vertical-align:middle}
.hc{display:block;min-width:54px;padding:9px 8px;border-radius:10px;font-size:14px;font-variant-numeric:tabular-nums;white-space:nowrap}.hc small{font-size:11px;margin-left:3px;opacity:.85}
.hc.none{color:var(--muted)}.hc.flag{background:var(--surface-2);color:var(--ink-2);font-size:12.5px}
.h0{background:var(--h0);color:var(--hi-a)}.h1{background:var(--h1);color:var(--hi-a)}.h2{background:var(--h2);color:var(--hi-b)}.h3{background:var(--h3);color:var(--hi-c)}.h4{background:var(--h4);color:var(--hi-c)}
.legend .hc{display:inline-block;min-width:22px;height:12px;padding:0;border-radius:4px;vertical-align:middle;margin:0 1px}
.chartbox{overflow-x:auto}.chart{display:block;width:100%;min-width:540px;height:auto;max-height:300px}.ch-grid{stroke:var(--line);stroke-width:1}
.ch-axis{fill:var(--ink-2);font-size:11.5px}.ch-lab{fill:var(--ink);font-size:12.5px}
.ch-line{fill:none;stroke:var(--accent);stroke-width:2;stroke-linejoin:round;stroke-linecap:round}
.ch-dot{fill:var(--accent);stroke:var(--surface);stroke-width:2}.ch-dot.part{fill:var(--surface);stroke:var(--accent)}
.ch-hit{fill:transparent}
.path{font-size:12.5px;display:inline-block;min-width:16em;vertical-align:middle}.copy{font:inherit;font-size:12px;margin-left:8px;padding:1px 10px;border-radius:999px;border:1px solid var(--line);background:transparent;color:var(--ink-2);cursor:pointer}
.copy:hover{background:var(--surface-2);color:var(--ink)}
.filter{font:inherit;font-size:14px;width:min(100%,24rem);margin:12px 0 4px;padding:8px 16px;border-radius:999px;border:1px solid var(--line);background:var(--bg);color:var(--ink)}.js .filter{display:block}
.tip{position:fixed;z-index:9;display:none;max-width:22rem;padding:7px 12px;border-radius:12px;background:var(--ink);color:var(--bg);font-size:12.5px;line-height:1.5;white-space:pre-line;pointer-events:none;overflow-wrap:anywhere}
.foot{margin-top:96px;color:var(--ink-2);font-size:12.5px}
@media (max-width:920px){.shell{display:block}.side{position:sticky;height:auto;flex-direction:row;align-items:center;gap:8px;padding:8px 12px;overflow-x:auto;z-index:5}.brand small,.side .btn{display:none}.brand{padding:0 8px 0 4px}.nav{flex-direction:row}.nav a{padding:6px 12px}main{padding-top:32px}html{scroll-padding-top:64px}.tvalue{font-size:44px}.ver>summary{grid-template-columns:auto minmax(0,1fr)}.vtime{grid-column:2}}
@media print{.side{display:none}.shell{display:block}}`

const viewScript = `(function(){var d=document,r=d.documentElement;r.classList.add('js');
var m=/[?#&]theme=(dark|light)/.exec(location.href),t=m&&m[1];
try{t=t||localStorage.getItem('hb-view-theme')}catch(e){}if(t)r.setAttribute('data-theme',t);
var b=d.getElementById('theme');if(b)b.onclick=function(){var c=r.getAttribute('data-theme')||
(matchMedia('(prefers-color-scheme:dark)').matches?'dark':'light'),n=c==='dark'?'light':'dark';
r.setAttribute('data-theme',n);try{localStorage.setItem('hb-view-theme',n)}catch(e){}};
var links=[].slice.call(d.querySelectorAll('.nav a'));
if('IntersectionObserver'in window){var io=new IntersectionObserver(function(es){es.forEach(function(e){
if(e.isIntersecting)links.forEach(function(a){a.classList.toggle('on',a.getAttribute('href')==='#'+e.target.id)})})},
{rootMargin:'-15% 0px -75% 0px'});[].forEach.call(d.querySelectorAll('main section[id]'),function(s){io.observe(s)})}
var tip=d.createElement('div');tip.className='tip';d.body.appendChild(tip);
[].forEach.call(d.querySelectorAll('[data-tip]'),function(el){el.removeAttribute('title');
var c=el.querySelector('title');if(c)c.parentNode.removeChild(c)});
function near(e){var el=e.target;while(el&&el.getAttribute){if(el.getAttribute('data-tip'))return el;el=el.parentNode}}
d.addEventListener('mousemove',function(e){var el=near(e);if(!el){tip.style.display='none';return}
tip.textContent=el.getAttribute('data-tip');tip.style.display='block';
var w=tip.offsetWidth,h=tip.offsetHeight,x=e.clientX+14,y=e.clientY+16;
if(x+w>innerWidth-8)x=Math.max(8,e.clientX-w-14);if(y+h>innerHeight-8)y=Math.max(8,e.clientY-h-16);
tip.style.left=x+'px';tip.style.top=y+'px'});
d.addEventListener('click',function(e){var el=e.target;if(!el.classList||!el.classList.contains('copy'))return;
var s=el.getAttribute('data-copy'),done=function(){el.textContent='已复制';setTimeout(function(){el.textContent='复制'},1200)};
if(navigator.clipboard&&navigator.clipboard.writeText){navigator.clipboard.writeText(s).then(done,old)}else old();
function old(){var a=d.createElement('textarea');a.value=s;d.body.appendChild(a);a.select();
try{d.execCommand('copy');done()}catch(x){}d.body.removeChild(a)}});
var f=d.getElementById('runfilter');if(f)f.oninput=function(){var q=f.value.toLowerCase();
[].forEach.call(f.parentNode.querySelectorAll('tbody tr'),function(tr){
tr.style.display=tr.textContent.toLowerCase().indexOf(q)<0?'none':''})};
function jump(){var id=decodeURIComponent(location.hash.slice(1)),el=id&&d.getElementById(id);
if(el&&el.tagName==='DETAILS'){el.open=true;el.scrollIntoView()}}jump();addEventListener('hashchange',jump);
var x=d.getElementById('expand');if(x)x.onclick=function(){var vs=d.querySelectorAll('details.ver'),
open=![].every.call(vs,function(v){return v.open});[].forEach.call(vs,function(v){v.open=open});
x.textContent=open?'全部收起':'全部展开'};})();`
