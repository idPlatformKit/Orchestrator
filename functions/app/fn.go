package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/crossplane/function-sdk-go/errors"
	"github.com/crossplane/function-sdk-go/logging"
	fnv1 "github.com/crossplane/function-sdk-go/proto/v1"
	"github.com/crossplane/function-sdk-go/request"
	"github.com/crossplane/function-sdk-go/resource"
	"github.com/crossplane/function-sdk-go/resource/composed"
	"github.com/crossplane/function-sdk-go/response"
	"google.golang.org/protobuf/types/known/durationpb"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Labels the Tenant composition puts on each environment's namespace.
const (
	labelTenant      = "platform.idplatformkit.io/tenant"
	labelEnvironment = "platform.idplatformkit.io/environment"

	// Labels this function puts on what it composes.
	labelApp       = "platform.idplatformkit.io/app"
	labelComponent = "platform.idplatformkit.io/component"
	// On the migration's Job, which isn't a component: no component's
	// selector may match its pods.
	labelTask = "platform.idplatformkit.io/task"

	// The services whose data the team confirmed can be deleted, comma
	// separated, or "*": until then, a service removed from the spec is
	// kept, and a policy refuses to delete the App (docs/compositions/app.md).
	annotationDeleteServices = "platform.idplatformkit.io/delete-services"

	// The key of the namespace in the required resources.
	requiredNamespace = "namespace"

	// The platform's Gateway, and the domain its wildcard certificate covers.
	gatewayName      = "platform"
	gatewayNamespace = "platform-gateway"
	gatewaySection   = "https"
	// Where Envoy Gateway runs the Gateway's proxy pods: the tenant
	// namespaces only accept traffic from their own pods otherwise.
	gatewayProxyNamespace = "envoy-gateway-system"
	domain                = "127.0.0.1.nip.io"
)

// Function composes an App.
type Function struct {
	fnv1.UnimplementedFunctionRunnerServiceServer

	log logging.Logger
}

// RunFunction runs the Function.
func (f *Function) RunFunction(_ context.Context, req *fnv1.RunFunctionRequest) (*fnv1.RunFunctionResponse, error) {
	rsp := response.To(req, response.DefaultTTL)

	oxr, err := request.GetObservedCompositeResource(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get the observed App"))
		return rsp, nil
	}
	ns := oxr.Resource.GetNamespace()

	// The environment comes from the namespace's labels, set by the Tenant
	// composition. Ask Crossplane for the namespace; it calls the function
	// again with it.
	rsp.Requirements = &fnv1.Requirements{Resources: map[string]*fnv1.ResourceSelector{
		requiredNamespace: {ApiVersion: "v1", Kind: "Namespace", Match: &fnv1.ResourceSelector_MatchName{MatchName: ns}},
	}}
	nss, resolved, err := request.GetRequiredResource(req, requiredNamespace)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get the App's namespace"))
		return rsp, nil
	}
	if !resolved {
		return rsp, nil
	}
	if len(nss) != 1 {
		response.Fatal(rsp, errors.Errorf("cannot read the namespace %q", ns))
		return rsp, nil
	}
	labels := nss[0].Resource.GetLabels()
	env := Environment{Name: labels[labelEnvironment], Tenant: labels[labelTenant]}
	if env.Name == "" || env.Tenant == "" {
		response.Fatal(rsp, errors.Errorf("namespace %q isn't a tenant's environment: an App lives in <tenant>-<environment>, created by a Tenant", ns))
		return rsp, nil
	}

	spec := Spec{}
	if err := oxr.Resource.GetValueInto("spec", &spec); err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot read the App's spec"))
		return rsp, nil
	}

	observed, err := request.GetObservedComposedResources(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get the observed resources"))
		return rsp, nil
	}

	confirmed := ParseDeleteServices(oxr.Resource.GetAnnotations()[annotationDeleteServices])
	c, err := Compose(oxr.Resource.GetName(), ns, env, spec, confirmed, observed)
	if err != nil {
		response.Fatal(rsp, err)
		return rsp, nil
	}

	desired, err := request.GetDesiredComposedResources(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get the desired resources"))
		return rsp, nil
	}
	for name, r := range c.Resources {
		desired[name] = r
	}
	if err := response.SetDesiredComposedResources(rsp, desired); err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot set the desired resources"))
		return rsp, nil
	}

	dxr, err := request.GetDesiredCompositeResource(req)
	if err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot get the desired App"))
		return rsp, nil
	}
	if err := dxr.Resource.SetValue("status", c.Status); err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot set the App's status"))
		return rsp, nil
	}
	if err := response.SetDesiredCompositeResource(rsp, dxr); err != nil {
		response.Fatal(rsp, errors.Wrap(err, "cannot set the desired App"))
		return rsp, nil
	}

	// Crossplane doesn't call the function again when a Job finishes: without
	// this, a migration's end is only seen at the next periodic reconcile, a
	// minute later.
	if c.Poll {
		rsp.Meta.Ttl = durationpb.New(migrationPoll)
	}

	for _, w := range c.Waiting {
		response.Normal(rsp, w)
	}
	for _, w := range c.Warnings {
		response.Warning(rsp, errors.New(w)).TargetComposite()
	}
	return rsp, nil
}

// Environment is where an App runs.
type Environment struct {
	Name   string // staging or prod
	Tenant string
}

// The rules of each environment. Unknown environments get staging's.
func (e Environment) replicas() int64 {
	if e.Name == "prod" {
		return 2
	}
	return 1
}

// Spec is the App's spec: the app's app.yaml, plus the images its CI built.
type Spec struct {
	Images     map[string]string    `json:"images"`
	Services   map[string]Service   `json:"services"`
	Components map[string]Component `json:"components"`
	Migrate    *Migrate             `json:"migrate"`
}

// Service is a service an app uses.
type Service struct {
	Type string `json:"type"`
}

// Component is a process of an app: a Deployment, or a CronJob when it has
// a schedule.
type Component struct {
	Image     string            `json:"image"`
	Command   []string          `json:"command"`
	Port      int64             `json:"port"`
	Schedule  string            `json:"schedule"`
	Env       map[string]string `json:"env"`
	Expose    *Expose           `json:"expose"`
	Resources Resources         `json:"resources"`
}

// Migrate is the task that runs, and must succeed, before a new version of
// the app's components rolls out.
type Migrate struct {
	Image     string            `json:"image"`
	Command   []string          `json:"command"`
	Env       map[string]string `json:"env"`
	Resources Resources         `json:"resources"`
}

// Expose publishes a component on the Gateway.
type Expose struct {
	Protocol string `json:"protocol"`
	Path     string `json:"path"`
}

// Resources of each replica of a component.
type Resources struct {
	CPU         string `json:"cpu"`
	Memory      string `json:"memory"`
	MemoryLimit string `json:"memoryLimit"`
}

// Composed is what an App composes.
type Composed struct {
	Resources map[resource.Name]*resource.DesiredComposed
	Status    map[string]any
	// Why components aren't deployed yet.
	Waiting []string
	// Data kept although the spec no longer asks for it.
	Warnings []string
	// A migration is running: call the function again soon.
	Poll bool
}

// How often the function is called while a migration runs.
const migrationPoll = 10 * time.Second

// Confirmed is the set of services whose data may be deleted.
type Confirmed struct {
	All   bool
	Names map[string]bool
}

// Has reports whether a service's data may be deleted.
func (c Confirmed) Has(service string) bool { return c.All || c.Names[service] }

// ParseDeleteServices reads the delete-services annotation: "db, cache", or
// "*" for every service.
func ParseDeleteServices(v string) Confirmed {
	c := Confirmed{Names: map[string]bool{}}
	for _, s := range strings.Split(v, ",") {
		s = strings.TrimSpace(s)
		switch s {
		case "":
		case "*":
			c.All = true
		default:
			c.Names[s] = true
		}
	}
	return c
}

// Compose an App: one platform API per service, and per component a
// Deployment, a Service, and a route on the Gateway when it's exposed.
func Compose(app, ns string, env Environment, spec Spec, confirmed Confirmed, observed map[resource.Name]resource.ObservedComposed) (*Composed, error) {
	out := &Composed{Resources: map[resource.Name]*resource.DesiredComposed{}}
	svcStatus := map[string]any{}
	cmpStatus := map[string]any{}

	host := fmt.Sprintf("%s-%s.%s", app, ns, domain)
	if l := len(app) + 1 + len(ns); l > 63 {
		return nil, errors.Errorf("the App's hostname label %s-%s is %d characters long, at most 63: shorten the App's name", app, ns, l)
	}

	// Services.
	servicesReady := map[string]bool{}
	for _, name := range sortedKeys(spec.Services) {
		s := spec.Services[name]
		kind, ok := serviceKinds[s.Type]
		if !ok {
			return nil, errors.Errorf("service %q: unknown type %q", name, s.Type)
		}
		rn := resource.Name(s.Type + "-" + name)
		obj := kind.compose(app, name, ns, confirmed.Has(name))
		ready := conditionTrue(observed, rn, "Ready")
		servicesReady[name] = ready
		add(out, rn, obj, ready)
		svcStatus[name] = map[string]any{"ready": ready, "secret": connSecret(app, name)}
	}

	// Services that were composed but are no longer in the spec, or whose
	// type changed, hold data: they're kept until their deletion is
	// confirmed, so that a removed line in app.yaml (and Argo CD's pruning)
	// can't drop a database. They're recomposed from their name,
	// <type>-<service>, which is why no service type may be named like the
	// other composed resources (deployment, service, route...).
	retained := map[string]any{}
	for _, rn := range sortedKeys(observed) {
		typ, name, ok := strings.Cut(string(rn), "-")
		kind, isService := serviceKinds[typ]
		if !ok || !isService {
			continue
		}
		if s, inSpec := spec.Services[name]; inSpec && s.Type == typ {
			continue
		}
		if confirmed.Has(name) {
			// Delete it only once Delete has reached the object that holds
			// the data: deleted earlier, the data would be kept (orphaned),
			// not dropped.
			if kind.deletes(observed[rn]) {
				out.Waiting = append(out.Waiting, fmt.Sprintf("service %s (%s) was removed and its deletion confirmed: deleting it and its data", name, typ))
				continue
			}
			add(out, rn, kind.compose(app, name, ns, true), false)
			retained[name] = map[string]any{"type": typ, "ready": false, "secret": connSecret(app, name)}
			out.Waiting = append(out.Waiting, fmt.Sprintf("service %s (%s) was removed and its deletion confirmed: waiting for its deletion policy to reach its data", name, typ))
			continue
		}
		ready := conditionTrue(observed, rn, "Ready")
		add(out, rn, kind.compose(app, name, ns, false), ready)
		retained[name] = map[string]any{"type": typ, "ready": ready, "secret": connSecret(app, name)}
		out.Warnings = append(out.Warnings, fmt.Sprintf(
			"service %s (%s) was removed from spec.services, but its data is kept: to delete it, add %s to the annotation %s",
			name, typ, name, annotationDeleteServices))
	}

	// The migration: a Job per version of the task, which must succeed
	// before the components get new images.
	mig, err := composeMigration(app, ns, spec, servicesReady, observed, out)
	if err != nil {
		return nil, err
	}

	// Components.
	var routes []routeRule
	for _, name := range sortedKeys(spec.Components) {
		c := spec.Components[name]
		image, ok := spec.Images[c.Image]
		if !ok {
			return nil, errors.Errorf("component %q: image %q isn't in spec.images", name, c.Image)
		}
		envVars, uses, err := resolveEnv(app, c.Env, spec.Services)
		if err != nil {
			return nil, errors.Wrapf(err, "component %q", name)
		}
		if c.Expose != nil && c.Port == 0 {
			return nil, errors.Errorf("component %q: expose needs a port", name)
		}
		scheduled := c.Schedule != ""
		if scheduled && (c.Port != 0 || c.Expose != nil) {
			return nil, errors.Errorf("component %q: a component with a schedule runs and exits: it can't have a port or expose", name)
		}
		// CronJob names are at most 52 characters: the CronJob controller
		// appends a timestamp to name its Jobs.
		if scheduled && len(app)+1+len(name) > 52 {
			return nil, errors.Errorf("component %q: a scheduled component's name, %s-%s, is at most 52 characters long: shorten it or the App's", name, app, name)
		}

		// A component starts once the services it uses are ready: their
		// connection Secrets exist then. Once deployed, it stays, even if a
		// service is briefly not ready.
		rn := resource.Name("deployment-" + name)
		if scheduled {
			rn = resource.Name("cronjob-" + name)
		}
		o, deployed := observed[rn]
		var missing []string
		for _, s := range uses {
			if !servicesReady[s] {
				missing = append(missing, s)
			}
		}
		if len(missing) > 0 && !deployed {
			out.Waiting = append(out.Waiting, fmt.Sprintf("component %s waits for the services %s", name, strings.Join(missing, ", ")))
			cmpStatus[name] = map[string]any{"ready": false, "replicas": int64(0)}
			continue
		}

		// Until the migration succeeds, a deployed component keeps the image
		// it runs, and a new one isn't deployed.
		if !mig.done {
			if !deployed {
				out.Waiting = append(out.Waiting, fmt.Sprintf("component %s waits for the migration", name))
				cmpStatus[name] = map[string]any{"ready": false, "replicas": int64(0)}
				continue
			}
			if current := runningImage(o, scheduled); current != "" && current != image {
				out.Waiting = append(out.Waiting, fmt.Sprintf("component %s keeps its current image until the migration succeeds", name))
				image = current
			}
		}

		if scheduled {
			add(out, rn, cronJob(app, name, ns, image, c, envVars), deployed)
			st := map[string]any{"ready": deployed, "schedule": c.Schedule}
			if deployed && o.Resource != nil {
				if t, ok, _ := unstructured.NestedString(o.Resource.Object, "status", "lastSuccessfulTime"); ok {
					st["lastSuccessfulTime"] = t
				}
			}
			cmpStatus[name] = st
			continue
		}

		replicas := env.replicas()
		available, ready := deploymentReady(observed, rn, replicas)
		add(out, rn, deployment(app, name, ns, image, c, envVars, replicas), ready)
		cmpStatus[name] = map[string]any{"ready": ready, "replicas": available}

		if c.Port != 0 {
			sn := resource.Name("service-" + name)
			_, exists := observed[sn]
			add(out, sn, kubeService(app, name, ns, c.Port), exists)
		}
		if c.Expose != nil {
			routes = append(routes, routeRule{component: name, path: c.Expose.Path, port: c.Port})
			nn := resource.Name("networkpolicy-" + name)
			_, exists := observed[nn]
			add(out, nn, gatewayIngress(app, name, ns, c.Port), exists)
		}
		if replicas > 1 {
			pn := resource.Name("pdb-" + name)
			_, exists := observed[pn]
			add(out, pn, pdb(app, name, ns), exists)
		}
	}

	status := map[string]any{"environment": env.Name, "services": svcStatus, "components": cmpStatus}
	if len(retained) > 0 {
		status["retainedServices"] = retained
	}
	if mig.status != nil {
		status["migration"] = mig.status
	}
	if len(routes) > 0 {
		rn := resource.Name("route")
		add(out, rn, httpRoute(app, ns, host, routes), routeAccepted(observed, rn))
		status["url"] = "https://" + host
	}
	out.Status = status
	return out, nil
}

func add(out *Composed, name resource.Name, obj map[string]any, ready bool) {
	cd := composed.New()
	cd.SetUnstructuredContent(obj)
	r := resource.ReadyFalse
	if ready {
		r = resource.ReadyTrue
	}
	out.Resources[name] = &resource.DesiredComposed{Resource: cd, Ready: r}
}

// serviceKind is a type of service: the platform API that provides it, and
// its outputs.
type serviceKind struct {
	// compose the service; deleteData: deleting it drops its data,
	// otherwise the data is kept.
	compose func(app, name, ns string, deleteData bool) map[string]any
	// deletes reports whether deleting the observed service now drops its
	// data, rather than keeping it.
	deletes func(o resource.ObservedComposed) bool
	// Outputs read from the connection Secret: output name → Secret key.
	keys map[string]string
	// Outputs built from the others: output name → template on them.
	derived map[string]string
}

var serviceKinds = map[string]serviceKind{
	"postgres": {
		compose: func(app, name, ns string, deleteData bool) map[string]any {
			policy := "Retain"
			if deleteData {
				policy = "Delete"
			}
			return map[string]any{
				"apiVersion": "database.idplatformkit.io/v1alpha1",
				"kind":       "PostgresDatabase",
				"metadata":   meta(app+"-"+name, ns, app, ""),
				"spec": map[string]any{
					"writeConnectionSecretToRef": map[string]any{"name": connSecret(app, name)},
					"deletionPolicy":             policy,
				},
			}
		},
		deletes: func(o resource.ObservedComposed) bool {
			if o.Resource == nil {
				return false
			}
			p, _, _ := unstructured.NestedSlice(o.Resource.Object, "status", "databaseManagementPolicies")
			return len(p) == 1 && p[0] == "*"
		},
		keys: map[string]string{
			"host": "host", "port": "port", "database": "dbname",
			"username": "username", "password": "password",
		},
		// provider-sql generates alphanumeric passwords, and usernames and
		// database names are <namespace>_<name>: safe in a URL as they are.
		derived: map[string]string{
			"url":     "postgres://${username}:${password}@${host}:${port}/${database}",
			"jdbcUrl": "jdbc:postgresql://${host}:${port}/${database}",
		},
	},
}

func connSecret(app, service string) string { return app + "-" + service + "-conn" }

var (
	reference = regexp.MustCompile(`\$\{([^}]*)\}`)
	output    = regexp.MustCompile(`\$\{([A-Za-z]+)\}`)
	notEnvVar = regexp.MustCompile(`[^A-Z0-9_]`)
)

// resolveEnv turns a component's env into container env vars. A value that
// is exactly one service output becomes a secretKeyRef. A value that mixes
// outputs, or uses a derived one (url), reads each output into a helper
// variable, IDPK_<SERVICE>_<OUTPUT>, and refers to it with Kubernetes'
// $(VAR) expansion. It returns the env vars and the services used.
func resolveEnv(app string, env map[string]string, services map[string]Service) ([]any, []string, error) {
	var helpers, vars []any
	helperSeen := map[string]bool{}
	used := map[string]bool{}

	for _, name := range sortedKeys(env) {
		value := env[name]
		// Kubernetes expands $(VAR) in values: escape what the app wrote.
		escaped := strings.ReplaceAll(value, "$(", "$$(")

		var refErr error
		type ref struct{ service, key string }
		var refs []ref
		expanded := reference.ReplaceAllStringFunc(escaped, func(m string) string {
			path := strings.Split(reference.FindStringSubmatch(m)[1], ".")
			if len(path) != 3 || path[0] != "services" {
				refErr = errors.Errorf("env %s: %s isn't a reference to a service output, ${services.<name>.<output>}", name, m)
				return m
			}
			s, ok := services[path[1]]
			if !ok {
				refErr = errors.Errorf("env %s: %s refers to service %q, which isn't in services", name, m, path[1])
				return m
			}
			kind := serviceKinds[s.Type]
			used[path[1]] = true
			if tpl, ok := kind.derived[path[2]]; ok {
				return output.ReplaceAllStringFunc(tpl, func(o string) string {
					k := kind.keys[output.FindStringSubmatch(o)[1]]
					refs = append(refs, ref{path[1], k})
					return "$(" + helperName(path[1], k) + ")"
				})
			}
			k, ok := kind.keys[path[2]]
			if !ok {
				refErr = errors.Errorf("env %s: %s: a %s service has no output %q (outputs: %s)", name, m, s.Type, path[2], strings.Join(outputs(kind), ", "))
				return m
			}
			refs = append(refs, ref{path[1], k})
			return "$(" + helperName(path[1], k) + ")"
		})
		if refErr != nil {
			return nil, nil, refErr
		}

		// Exactly one plain output: read it directly.
		if len(refs) == 1 && expanded == "$("+helperName(refs[0].service, refs[0].key)+")" {
			vars = append(vars, secretEnv(name, connSecret(app, refs[0].service), refs[0].key))
			continue
		}
		for _, r := range refs {
			h := helperName(r.service, r.key)
			if !helperSeen[h] {
				helperSeen[h] = true
				helpers = append(helpers, secretEnv(h, connSecret(app, r.service), r.key))
			}
		}
		vars = append(vars, map[string]any{"name": name, "value": expanded})
	}

	// Helpers come first: $(VAR) only expands variables defined before.
	sort.Slice(helpers, func(i, j int) bool {
		return helpers[i].(map[string]any)["name"].(string) < helpers[j].(map[string]any)["name"].(string)
	})
	return append(helpers, vars...), sortedKeys(used), nil
}

func helperName(service, key string) string {
	return "IDPK_" + notEnvVar.ReplaceAllString(strings.ToUpper(service+"_"+key), "_")
}

func secretEnv(name, secret, key string) map[string]any {
	return map[string]any{
		"name": name,
		"valueFrom": map[string]any{
			"secretKeyRef": map[string]any{"name": secret, "key": key},
		},
	}
}

func outputs(k serviceKind) []string {
	var o []string
	for n := range k.keys {
		o = append(o, n)
	}
	for n := range k.derived {
		o = append(o, n)
	}
	sort.Strings(o)
	return o
}

func meta(name, ns, app, component string) map[string]any {
	labels := map[string]any{
		"app.kubernetes.io/name":       app,
		"app.kubernetes.io/managed-by": "crossplane",
		labelApp:                       app,
	}
	if component != "" {
		labels["app.kubernetes.io/component"] = component
		labels[labelComponent] = component
	}
	return map[string]any{"name": name, "namespace": ns, "labels": labels}
}

func selector(app, component string) map[string]any {
	return map[string]any{labelApp: app, labelComponent: component}
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

// container runs one of the app's images, under Pod Security restricted.
func container(name, image string, command []string, res Resources, envVars []any) map[string]any {
	c := map[string]any{
		"name":  name,
		"image": image,
		"resources": map[string]any{
			"requests": map[string]any{"cpu": orDefault(res.CPU, "50m"), "memory": orDefault(res.Memory, "64Mi")},
			"limits":   map[string]any{"memory": orDefault(res.MemoryLimit, "256Mi")},
		},
		// Pod Security restricted, which prod enforces: the same in every
		// environment, so that what runs in staging runs in prod.
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"capabilities":             map[string]any{"drop": []any{"ALL"}},
			"runAsNonRoot":             true,
			"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
		},
	}
	if len(command) > 0 {
		cmd := make([]any, len(command))
		for i, a := range command {
			cmd[i] = a
		}
		c["command"] = cmd
	}
	if len(envVars) > 0 {
		c["env"] = envVars
	}
	return c
}

func podTemplate(labels map[string]any, c map[string]any, restartPolicy string) map[string]any {
	spec := map[string]any{
		"containers":                   []any{c},
		"automountServiceAccountToken": false,
	}
	if restartPolicy != "" {
		spec["restartPolicy"] = restartPolicy
	}
	return map[string]any{"metadata": map[string]any{"labels": labels}, "spec": spec}
}

func deployment(app, name, ns, image string, c Component, envVars []any, replicas int64) map[string]any {
	ctr := container(name, image, c.Command, c.Resources, envVars)
	if c.Port != 0 {
		ctr["ports"] = []any{map[string]any{"name": "http", "containerPort": c.Port}}
		ctr["readinessProbe"] = map[string]any{"httpGet": map[string]any{"path": "/readyz", "port": "http"}}
		ctr["livenessProbe"] = map[string]any{"httpGet": map[string]any{"path": "/healthz", "port": "http"}}
	}
	return map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   meta(app+"-"+name, ns, app, name),
		"spec": map[string]any{
			"replicas": replicas,
			"selector": map[string]any{"matchLabels": selector(app, name)},
			"template": podTemplate(meta("", "", app, name)["labels"].(map[string]any), ctr, ""),
		},
	}
}

// cronJob runs a scheduled component, in UTC, one run at a time.
func cronJob(app, name, ns, image string, c Component, envVars []any) map[string]any {
	labels := meta("", "", app, name)["labels"].(map[string]any)
	return map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "CronJob",
		"metadata":   meta(app+"-"+name, ns, app, name),
		"spec": map[string]any{
			"schedule":                   c.Schedule,
			"timeZone":                   "Etc/UTC",
			"concurrencyPolicy":          "Forbid",
			"successfulJobsHistoryLimit": int64(3),
			"failedJobsHistoryLimit":     int64(3),
			"jobTemplate": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{
					"backoffLimit": int64(2),
					"template":     podTemplate(labels, container(name, image, c.Command, c.Resources, envVars), "Never"),
				},
			},
		},
	}
}

// migration is where the app's migration stands.
type migration struct {
	// done: the spec has no migration, or its current Job succeeded. Until
	// then, components don't get new images.
	done   bool
	status map[string]any
}

// composeMigration composes the Job of the current version of spec.migrate:
// its name ends with a hash of its pod template, so a new image, command or
// env makes a new Job, and the previous one is deleted.
func composeMigration(app, ns string, spec Spec, servicesReady map[string]bool, observed map[resource.Name]resource.ObservedComposed, out *Composed) (migration, error) {
	m := spec.Migrate
	if m == nil {
		return migration{done: true}, nil
	}
	image, ok := spec.Images[m.Image]
	if !ok {
		return migration{}, errors.Errorf("migrate: image %q isn't in spec.images", m.Image)
	}
	envVars, uses, err := resolveEnv(app, m.Env, spec.Services)
	if err != nil {
		return migration{}, errors.Wrap(err, "migrate")
	}
	labels := meta("", "", app, "")["labels"].(map[string]any)
	labels[labelTask] = "migrate"
	tpl := podTemplate(labels, container("migrate", image, m.Command, m.Resources, envVars), "Never")
	b, err := json.Marshal(tpl)
	if err != nil {
		return migration{}, errors.Wrap(err, "migrate")
	}
	sum := sha256.Sum256(b)
	hash := hex.EncodeToString(sum[:])[:10]
	name := app + "-migrate-" + hash
	// A Job's name is a label of its pods: at most 63 characters.
	if len(name) > 63 {
		return migration{}, errors.Errorf("migrate: the Job's name, %s, is %d characters long, at most 63: shorten the App's name", name, len(name))
	}
	rn := resource.Name("migrate-" + hash)
	_, exists := observed[rn]

	var missing []string
	for _, s := range uses {
		if !servicesReady[s] {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 && !exists {
		out.Waiting = append(out.Waiting, fmt.Sprintf("the migration waits for the services %s", strings.Join(missing, ", ")))
		return migration{status: map[string]any{"job": name, "state": "Waiting"}}, nil
	}

	state := "Running"
	switch {
	case conditionTrue(observed, rn, "Complete"):
		state = "Succeeded"
	case conditionTrue(observed, rn, "Failed"):
		state = "Failed"
		out.Warnings = append(out.Warnings, fmt.Sprintf(
			"the migration Job %s failed: the components keep their current images. Push a fixed version, or delete the Job to run it again", name))
	default:
		out.Waiting = append(out.Waiting, fmt.Sprintf("the migration Job %s is running", name))
		out.Poll = true
	}
	add(out, rn, map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata":   map[string]any{"name": name, "namespace": ns, "labels": labels},
		"spec": map[string]any{
			"backoffLimit":          int64(2),
			"activeDeadlineSeconds": int64(900),
			"template":              tpl,
		},
	}, state == "Succeeded")
	return migration{done: state == "Succeeded", status: map[string]any{"job": name, "state": state}}, nil
}

// runningImage is the image a deployed component runs.
func runningImage(o resource.ObservedComposed, scheduled bool) string {
	if o.Resource == nil {
		return ""
	}
	path := []string{"spec", "template", "spec", "containers"}
	if scheduled {
		path = []string{"spec", "jobTemplate", "spec", "template", "spec", "containers"}
	}
	cs, _, _ := unstructured.NestedSlice(o.Resource.Object, path...)
	if len(cs) == 0 {
		return ""
	}
	c, _ := cs[0].(map[string]any)
	img, _ := c["image"].(string)
	return img
}

func kubeService(app, name, ns string, port int64) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata":   meta(app+"-"+name, ns, app, name),
		"spec": map[string]any{
			"selector": selector(app, name),
			"ports":    []any{map[string]any{"name": "http", "port": port, "targetPort": "http"}},
		},
	}
}

func pdb(app, name, ns string) map[string]any {
	return map[string]any{
		"apiVersion": "policy/v1",
		"kind":       "PodDisruptionBudget",
		"metadata":   meta(app+"-"+name, ns, app, name),
		"spec": map[string]any{
			"maxUnavailable": int64(1),
			"selector":       map[string]any{"matchLabels": selector(app, name)},
		},
	}
}

// gatewayIngress lets the Gateway's proxy reach an exposed component, on its
// port only.
func gatewayIngress(app, name, ns string, port int64) map[string]any {
	return map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "NetworkPolicy",
		"metadata":   meta(app+"-"+name+"-from-gateway", ns, app, name),
		"spec": map[string]any{
			"podSelector": map[string]any{"matchLabels": selector(app, name)},
			"policyTypes": []any{"Ingress"},
			"ingress": []any{map[string]any{
				"from": []any{map[string]any{"namespaceSelector": map[string]any{
					"matchLabels": map[string]any{"kubernetes.io/metadata.name": gatewayProxyNamespace},
				}}},
				"ports": []any{map[string]any{"port": port}},
			}},
		},
	}
}

type routeRule struct {
	component string
	path      string
	port      int64
}

func httpRoute(app, ns, host string, rules []routeRule) map[string]any {
	// The longest path first, so /api isn't shadowed by /. The Gateway sorts
	// them anyway; this keeps the output stable.
	sort.SliceStable(rules, func(i, j int) bool { return len(rules[i].path) > len(rules[j].path) })
	var rs []any
	for _, r := range rules {
		rs = append(rs, map[string]any{
			"matches":     []any{map[string]any{"path": map[string]any{"type": "PathPrefix", "value": orDefault(r.path, "/")}}},
			"backendRefs": []any{map[string]any{"name": app + "-" + r.component, "port": r.port}},
		})
	}
	return map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "HTTPRoute",
		"metadata":   meta(app, ns, app, ""),
		"spec": map[string]any{
			"parentRefs": []any{map[string]any{"name": gatewayName, "namespace": gatewayNamespace, "sectionName": gatewaySection}},
			"hostnames":  []any{host},
			"rules":      rs,
		},
	}
}

// Readiness of observed resources.

func conditionTrue(observed map[resource.Name]resource.ObservedComposed, name resource.Name, condition string) bool {
	o, ok := observed[name]
	if !ok {
		return false
	}
	conds, _, _ := unstructured.NestedSlice(o.Resource.Object, "status", "conditions")
	return hasTrue(conds, condition)
}

func hasTrue(conds []any, condition string) bool {
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if ok && m["type"] == condition && m["status"] == "True" {
			return true
		}
	}
	return false
}

func deploymentReady(observed map[resource.Name]resource.ObservedComposed, name resource.Name, replicas int64) (int64, bool) {
	o, ok := observed[name]
	if !ok {
		return 0, false
	}
	obj := o.Resource.Object
	gen := nestedInt(obj, "metadata", "generation")
	seen := nestedInt(obj, "status", "observedGeneration")
	updated := nestedInt(obj, "status", "updatedReplicas")
	available := nestedInt(obj, "status", "availableReplicas")
	return available, seen >= gen && updated >= replicas && available >= replicas
}

// nestedInt reads a number of an observed resource. Observed resources reach
// the function as protobuf Structs, whose numbers are float64:
// unstructured.NestedInt64 finds no int64 there and returns 0.
func nestedInt(obj map[string]any, fields ...string) int64 {
	v, _, _ := unstructured.NestedFieldNoCopy(obj, fields...)
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

func routeAccepted(observed map[resource.Name]resource.ObservedComposed, name resource.Name) bool {
	o, ok := observed[name]
	if !ok {
		return false
	}
	parents, _, _ := unstructured.NestedSlice(o.Resource.Object, "status", "parents")
	for _, p := range parents {
		m, ok := p.(map[string]any)
		if !ok {
			continue
		}
		if conds, _ := m["conditions"].([]any); hasTrue(conds, "Accepted") {
			return true
		}
	}
	return false
}

func sortedKeys[K ~string, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}
