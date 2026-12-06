// Package appspec is the spec of an App, the app's app.yaml, and how its env
// references to service outputs resolve. function-app composes it in the
// cluster; the idpk CLI (github.com/idPlatformKit/idpk) runs it locally, with
// this same code, so that an app gets the same environment variables in both.
//
// It depends on the standard library only.
package appspec

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Spec is the App's spec: the app's app.yaml, plus the images its CI built.
type Spec struct {
	Images     map[string]string    `json:"images,omitempty"`
	Services   map[string]Service   `json:"services,omitempty"`
	Components map[string]Component `json:"components"`
	Migrate    *Migrate             `json:"migrate,omitempty"`
}

// Service is a service an app uses.
type Service struct {
	Type string `json:"type"`
}

// Component is a process of an app: a Deployment, or a CronJob when it has
// a schedule.
type Component struct {
	Image     string            `json:"image"`
	Command   []string          `json:"command,omitempty"`
	Port      int64             `json:"port,omitempty"`
	Schedule  string            `json:"schedule,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Expose    *Expose           `json:"expose,omitempty"`
	Resources Resources         `json:"resources,omitempty"`
}

// Migrate is the task that runs, and must succeed, before a new version of
// the app's components rolls out.
type Migrate struct {
	Image     string            `json:"image"`
	Command   []string          `json:"command,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Resources Resources         `json:"resources,omitempty"`
}

// Expose publishes a component on the Gateway.
type Expose struct {
	Protocol string `json:"protocol,omitempty"`
	Path     string `json:"path,omitempty"`
}

// Resources of each replica of a component.
type Resources struct {
	CPU         string `json:"cpu,omitempty"`
	Memory      string `json:"memory,omitempty"`
	MemoryLimit string `json:"memoryLimit,omitempty"`
}

// ServiceType is what a type of service gives the app: its outputs.
type ServiceType struct {
	// Outputs read from the service's connection details: output name → key.
	Keys map[string]string
	// Outputs built from the others: output name → template on them.
	Derived map[string]string
}

// Outputs lists the outputs of a type of service, sorted.
func (t ServiceType) Outputs() []string {
	var o []string
	for n := range t.Keys {
		o = append(o, n)
	}
	for n := range t.Derived {
		o = append(o, n)
	}
	sort.Strings(o)
	return o
}

// ServiceTypes are the types of services an app can use.
var ServiceTypes = map[string]ServiceType{
	"postgres": {
		Keys: map[string]string{
			"host": "host", "port": "port", "database": "dbname",
			"username": "username", "password": "password",
		},
		// provider-sql generates alphanumeric passwords, and usernames and
		// database names are <namespace>_<name>: safe in a URL as they are.
		Derived: map[string]string{
			"url":     "postgres://${username}:${password}@${host}:${port}/${database}",
			"jdbcUrl": "jdbc:postgresql://${host}:${port}/${database}",
		},
	},
}

// EnvVar is an environment variable of a container: a value, or a key of a
// service's connection details.
type EnvVar struct {
	Name string
	// Value may refer to variables defined before it, with Kubernetes'
	// $(VAR) expansion.
	Value string
	// From, when set, instead of Value.
	From *ServiceKey
}

// ServiceKey is a key of a service's connection details.
type ServiceKey struct {
	Service string
	Key     string
}

var (
	reference = regexp.MustCompile(`\$\{([^}]*)\}`)
	output    = regexp.MustCompile(`\$\{([A-Za-z]+)\}`)
	notEnvVar = regexp.MustCompile(`[^A-Z0-9_]`)
)

// ResolveEnv turns an env, with its references to service outputs, into
// container env vars. A value that is exactly one service output reads it
// directly. A value that mixes outputs, or uses a derived one (url), reads
// each output into a helper variable, IDPK_<SERVICE>_<KEY>, and refers to it
// with Kubernetes' $(VAR) expansion; helpers come first, since $(VAR) only
// expands variables defined before. It returns the env vars and the services
// used.
func ResolveEnv(env map[string]string, services map[string]Service) ([]EnvVar, []string, error) {
	var helpers, vars []EnvVar
	helperSeen := map[string]bool{}
	used := map[string]bool{}

	for _, name := range sortedKeys(env) {
		value := env[name]
		// Kubernetes expands $(VAR) in values: escape what the app wrote.
		escaped := strings.ReplaceAll(value, "$(", "$$(")

		var refErr error
		var refs []ServiceKey
		expanded := reference.ReplaceAllStringFunc(escaped, func(m string) string {
			path := strings.Split(reference.FindStringSubmatch(m)[1], ".")
			if len(path) != 3 || path[0] != "services" {
				refErr = fmt.Errorf("env %s: %s isn't a reference to a service output, ${services.<name>.<output>}", name, m)
				return m
			}
			s, ok := services[path[1]]
			if !ok {
				refErr = fmt.Errorf("env %s: %s refers to service %q, which isn't in services", name, m, path[1])
				return m
			}
			t, ok := ServiceTypes[s.Type]
			if !ok {
				refErr = fmt.Errorf("env %s: %s: service %q has an unknown type %q", name, m, path[1], s.Type)
				return m
			}
			used[path[1]] = true
			if tpl, ok := t.Derived[path[2]]; ok {
				return output.ReplaceAllStringFunc(tpl, func(o string) string {
					k := t.Keys[output.FindStringSubmatch(o)[1]]
					refs = append(refs, ServiceKey{path[1], k})
					return "$(" + HelperName(path[1], k) + ")"
				})
			}
			k, ok := t.Keys[path[2]]
			if !ok {
				refErr = fmt.Errorf("env %s: %s: a %s service has no output %q (outputs: %s)", name, m, s.Type, path[2], strings.Join(t.Outputs(), ", "))
				return m
			}
			refs = append(refs, ServiceKey{path[1], k})
			return "$(" + HelperName(path[1], k) + ")"
		})
		if refErr != nil {
			return nil, nil, refErr
		}

		// Exactly one plain output: read it directly.
		if len(refs) == 1 && expanded == "$("+HelperName(refs[0].Service, refs[0].Key)+")" {
			r := refs[0]
			vars = append(vars, EnvVar{Name: name, From: &r})
			continue
		}
		for _, r := range refs {
			h := HelperName(r.Service, r.Key)
			if !helperSeen[h] {
				helperSeen[h] = true
				r := r
				helpers = append(helpers, EnvVar{Name: h, From: &r})
			}
		}
		vars = append(vars, EnvVar{Name: name, Value: expanded})
	}

	sort.Slice(helpers, func(i, j int) bool { return helpers[i].Name < helpers[j].Name })
	return append(helpers, vars...), sortedKeys(used), nil
}

// HelperName is the helper variable holding a key of a service's connection
// details.
func HelperName(service, key string) string {
	return "IDPK_" + notEnvVar.ReplaceAllString(strings.ToUpper(service+"_"+key), "_")
}

// Values gives env vars their values, as the kubelet would: keys of
// connection details read with lookup, then $(VAR) expanded against the
// variables defined before, $$ reduced to $. It returns NAME=value pairs, in
// order.
func Values(vars []EnvVar, lookup func(ServiceKey) (string, error)) ([]string, error) {
	defined := map[string]string{}
	out := make([]string, 0, len(vars))
	for _, v := range vars {
		var value string
		if v.From != nil {
			s, err := lookup(*v.From)
			if err != nil {
				return nil, fmt.Errorf("env %s: %w", v.Name, err)
			}
			value = s
		} else {
			value = Expand(v.Value, defined)
		}
		defined[v.Name] = value
		out = append(out, v.Name+"="+value)
	}
	return out, nil
}

// Expand applies Kubernetes' expansion of env values: $(VAR) becomes VAR's
// value when it's defined, and stays as written otherwise; $$ becomes $.
func Expand(s string, defined map[string]string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case '$':
			b.WriteByte('$')
			i++
		case '(':
			end := strings.IndexByte(s[i+2:], ')')
			if end < 0 {
				b.WriteString(s[i:])
				return b.String()
			}
			name := s[i+2 : i+2+end]
			if v, ok := defined[name]; ok {
				b.WriteString(v)
			} else {
				b.WriteString("$(" + name + ")")
			}
			i += 2 + end
		default:
			b.WriteByte('$')
		}
	}
	return b.String()
}

func sortedKeys[K ~string, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}
