// Package archtest 以测试断言守卫后端源码分层、包依赖方向与数据结构命名，规则与仓库 AGENTS.md「架构与编码」一致。
// 只解析非测试文件的 import，不加载类型信息，可在 make check 中离线运行。
package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const module = "wattharbor"

// pkgInfo 描述一个包目录（相对 backend/，斜杠分隔）的直接 import 与源文件内容。
type pkgInfo struct {
	imports map[string]bool
	sources map[string]string // 文件名 -> 源码（不含 _test.go）
}

func backendRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位 archtest 源文件")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func loadPackages(t *testing.T) map[string]*pkgInfo {
	t.Helper()
	root := backendRoot(t)
	pkgs := map[string]*pkgInfo{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == "testdata" || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, path, raw, parser.ImportsOnly)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, filepath.Dir(path))
		rel = filepath.ToSlash(rel)
		p := pkgs[rel]
		if p == nil {
			p = &pkgInfo{imports: map[string]bool{}, sources: map[string]string{}}
			pkgs[rel] = p
		}
		p.sources[filepath.Base(path)] = string(raw)
		for _, spec := range f.Imports {
			ip, _ := strconv.Unquote(spec.Path.Value)
			p.imports[ip] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描源码失败: %v", err)
	}
	return pkgs
}

// under 判断相对包路径 dir 是否等于 prefix 或位于其下。
func under(dir, prefix string) bool {
	return dir == prefix || strings.HasPrefix(dir, prefix+"/")
}

// localImport 返回模块内 import 对应的相对目录；外部依赖返回 ok=false。
func localImport(ip string) (string, bool) {
	if ip == module {
		return "", true
	}
	rest, ok := strings.CutPrefix(ip, module+"/")
	return rest, ok
}

type rule struct {
	name string
	// from 为受约束的包目录前缀。
	from []string
	// except 为豁免的包目录前缀。
	except []string
	// deny 为禁止引用的目录前缀（模块内）或外部 import 前缀（含子包）。
	deny []string
	// exactDeny 为精确禁止引用的外部包名（不匹配其子包）。
	exactDeny []string
	// onlyLocal 非空时，模块内 import 只能落在这些前缀下。
	onlyLocal []string
}

func matchAny(dir string, prefixes []string) bool {
	for _, p := range prefixes {
		if under(dir, p) {
			return true
		}
	}
	return false
}

func TestLayerDependencies(t *testing.T) {
	pkgs := loadPackages(t)
	rules := []rule{
		{name: "cmd 只装配进程包、平台迁移与开发工具", from: []string{"cmd"},
			deny: []string{"internal/domain", "internal/integration", "internal/kit", "internal/protocol"}},
		{name: "Central 三个接口面互不引用（adminapi）", from: []string{"internal/central/adminapi"},
			deny: []string{"internal/central/userapi", "internal/central/internalapi"}},
		{name: "Central 三个接口面互不引用（userapi）", from: []string{"internal/central/userapi"},
			deny: []string{"internal/central/adminapi", "internal/central/internalapi"}},
		{name: "Central 三个接口面互不引用（internalapi）", from: []string{"internal/central/internalapi"},
			deny: []string{"internal/central/adminapi", "internal/central/userapi"}},
		{name: "Gateway 独立部署，不依赖 Central 业务", from: []string{"internal/gateway"},
			deny: []string{"internal/central", "internal/domain", "internal/integration", "internal/devtools", "internal/simulator"}},
		{name: "Simulator 只依赖协议包", from: []string{"internal/simulator"},
			onlyLocal: []string{"internal/simulator", "internal/protocol"}},
		{name: "协议包保持纯计算", from: []string{"internal/protocol"},
			onlyLocal: []string{"internal/protocol"}},
		{name: "kit 为零依赖纯工具", from: []string{"internal/kit"},
			onlyLocal: []string{"internal/kit"}},
		{name: "业务模块不依赖进程、接口层与 Web 框架", from: []string{"internal/domain"},
			deny: []string{
				"internal/central", "internal/gateway", "internal/simulator", "internal/devtools",
				"go.laravel.com/web", "go.laravel.com/routing", "go.laravel.com/middleware",
				"go.laravel.com/auth", "go.laravel.com/console", "go.laravel.com/session",
				"go.laravel.com/cookie", "go.laravel.com/inertia", "go.laravel.com/view",
			},
			exactDeny: []string{"go.laravel.com"}},
		{name: "外部系统适配器不依赖业务与进程", from: []string{"internal/integration"},
			deny: []string{"internal/domain", "internal/central", "internal/gateway", "internal/devtools"}},
		{name: "平台基础设施无业务语义", from: []string{"internal/platform"},
			deny: []string{"internal/domain", "internal/central", "internal/gateway", "internal/integration", "internal/devtools", "internal/simulator"}},
		{name: "开发工具只能由 cmd/central 引用", from: []string{"internal", "cmd"},
			except: []string{"cmd/central", "internal/devtools"}, deny: []string{"internal/devtools"}},
		{name: "进程组合根只能由 cmd 引用", from: []string{"internal"},
			except: []string{"internal/central", "internal/gateway"}, deny: []string{"internal/central", "internal/gateway"}},
		{name: "进程组合根之间互不引用（central）", from: []string{"internal/central"},
			deny: []string{"internal/gateway"}},
	}
	var violations []string
	dirs := make([]string, 0, len(pkgs))
	for d := range pkgs {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, r := range rules {
		for _, dir := range dirs {
			if !matchAny(dir, r.from) || matchAny(dir, r.except) {
				continue
			}
			for ip := range pkgs[dir].imports {
				local, isLocal := localImport(ip)
				bad := false
				if isLocal {
					bad = matchAny(local, r.deny) ||
						(len(r.onlyLocal) > 0 && !matchAny(local, r.onlyLocal))
				} else {
					for _, d := range r.deny {
						if ip == d || strings.HasPrefix(ip, d+"/") {
							bad = true
						}
					}
					for _, d := range r.exactDeny {
						if ip == d {
							bad = true
						}
					}
				}
				if bad {
					violations = append(violations, r.name+": "+dir+" -> "+ip)
				}
			}
		}
	}
	sort.Strings(violations)
	for _, v := range violations {
		t.Error(v)
	}
}

// dbCall 匹配直接执行 SQL、开启事务或调用 ORM/QueryBuilder 的操作。
var dbCall = regexp.MustCompile(`\.(QueryContext|QueryRowContext|ExecContext|BeginTx|PrepareContext)\(|\b(db\.(Select|SelectOne|SelectInto|SelectOneInto|Exec|Unprepared|Table|TableSub|Cursor)|model\.(Query|Find|FindMany|Create|InsertMany|Update|Save|Delete|FromRoute|FromRouteBy|Related))\(`)

// TestAPILayerHasNoDirectSQL 断言 Central 与 Gateway 的 *api 接口包不直接访问数据库：
// 处理器只做鉴权、绑定、调用用例与响应映射，SQL 归属 internal/domain/* 或 internal/gateway/store。
func TestAPILayerHasNoDirectSQL(t *testing.T) {
	pkgs := loadPackages(t)
	for dir, p := range pkgs {
		if !strings.HasSuffix(dir, "api") || !(under(dir, "internal/central") || under(dir, "internal/gateway")) {
			continue
		}
		for file, src := range p.sources {
			if n := len(dbCall.FindAllString(src, -1)); n > 0 {
				t.Errorf("%s/%s 直接访问数据库 %d 处：请把 SQL 放入所属 domain 仓储或 gateway/store", dir, file, n)
			}
		}
	}
}

// bannedTypeSuffix 匹配被 Request/Reply/Entity 命名规则取代的类型后缀：
// 请求与入参用 Request，响应与出参（含列表元素、视图）用 Reply，业务实体与表映射模型用 Entity。
var bannedTypeSuffix = regexp.MustCompile(`(Input|Params|Param|Args|Req|Result|Response|Resp|View|DTO|Dto|Payload|Row|Record|Info|Model|Item|Raw)$`)

func TestTypeNamingSuffix(t *testing.T) {
	root := backendRoot(t)
	fset := token.NewFileSet()
	var violations []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == "testdata" || strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				name := spec.(*ast.TypeSpec).Name.Name
				if bannedTypeSuffix.MatchString(name) {
					rel, _ := filepath.Rel(root, path)
					violations = append(violations, filepath.ToSlash(rel)+": "+name)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描源码失败: %v", err)
	}
	sort.Strings(violations)
	for _, v := range violations {
		t.Errorf("类型命名须使用 Request/Reply/Entity 后缀: %s", v)
	}
}
