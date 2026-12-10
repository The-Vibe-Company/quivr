// Package routing serves generated contract routes without implicit HEAD,
// redirects or path normalization. Identifiers use the original decoded path,
// matching the HTTP API's established behavior.
package routing

import (
	"fmt"
	"net/http"
	"strings"
)

// PathMatch gives a transport its matched path when the method is absent.
// Handler is nil for an unknown path. A dynamic plugin route may explicitly
// call Handler with the original method to preserve plugin-owned dispatch.
type PathMatch struct {
	Pattern string
	Handler http.HandlerFunc
}

type segment struct {
	literal    string
	paramName  string
	isParam    bool
	isWildcard bool
}

type route struct {
	method, path string
	segments     []segment
	handler      http.HandlerFunc
	specificity  int
	order        int
}

type exactRoute struct {
	method  string
	handler http.HandlerFunc
}

type exactEntry struct {
	path    string
	method  string
	handler http.HandlerFunc
	more    []exactRoute
}

func (e *exactEntry) hasMethod(method string) bool {
	if e.method == method {
		return true
	}
	for _, r := range e.more {
		if r.method == method {
			return true
		}
	}
	return false
}

func (e *exactEntry) handlerFor(method string) http.HandlerFunc {
	if e.method == method {
		return e.handler
	}
	for _, r := range e.more {
		if r.method == method {
			return r.handler
		}
	}
	return nil
}

// Mux implements the generated server's ServeMux registration interface.
// Registrations finish before it serves concurrent requests.
type Mux struct {
	routes          []route
	exact           map[string]*exactEntry
	bySegCount      [][]route
	wildcards       []route
	minWildcardSegs int
	aliases         map[string]string
	fallback        func(http.ResponseWriter, *http.Request, PathMatch)
	allow           func(string) bool
}

func New(fallback func(http.ResponseWriter, *http.Request, PathMatch)) *Mux {
	return &Mux{
		exact:    map[string]*exactEntry{},
		aliases:  map[string]string{},
		fallback: fallback,
	}
}

// NewFiltered creates a Mux that registers only contract routes and aliases
// whose canonical path satisfies allow.
func NewFiltered(fallback func(http.ResponseWriter, *http.Request, PathMatch), allow func(string) bool) *Mux {
	return &Mux{
		exact:    map[string]*exactEntry{},
		aliases:  map[string]string{},
		fallback: fallback,
		allow:    allow,
	}
}

func (m *Mux) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	method, path, ok := strings.Cut(pattern, " ")
	if !ok || method == "" || path == "" || handler == nil {
		panic("contract route requires method, path and handler")
	}
	if m.allow != nil && !m.allow(path) {
		return
	}
	for _, r := range m.routes {
		if r.method == method && r.path == path {
			panic("duplicate contract route: " + pattern)
		}
	}
	segs, specificity, isStatic, hasWildcard := parseSegments(path)
	r := route{
		method:      method,
		path:        path,
		segments:    segs,
		handler:     handler,
		specificity: specificity,
		order:       len(m.routes),
	}
	m.routes = append(m.routes, r)

	if isStatic {
		if m.exact == nil {
			m.exact = map[string]*exactEntry{}
		}
		if entry := m.exact[path]; entry != nil {
			entry.more = append(entry.more, exactRoute{method: method, handler: handler})
		} else {
			m.exact[path] = &exactEntry{
				path:    path,
				method:  method,
				handler: handler,
			}
		}
		return
	}

	if hasWildcard {
		m.wildcards = insertSorted(m.wildcards, r)
		if m.minWildcardSegs == 0 || len(segs) < m.minWildcardSegs {
			m.minWildcardSegs = len(segs)
		}
		return
	}

	n := len(segs)
	if n >= len(m.bySegCount) {
		grown := make([][]route, n+1)
		copy(grown, m.bySegCount)
		m.bySegCount = grown
	}
	m.bySegCount[n] = insertSorted(m.bySegCount[n], r)
}

// HandleAlias records a contract-declared exact alias after route registration.
// A missing canonical target fails startup instead of becoming a dead route.
func (m *Mux) HandleAlias(alias, target string) error {
	if m.allow != nil && !m.allow(target) {
		return nil
	}
	for _, route := range m.routes {
		if route.path == target {
			if m.aliases == nil {
				m.aliases = map[string]string{}
			}
			m.aliases[alias] = target
			return nil
		}
	}
	return fmt.Errorf("route alias %s has no contract target %s", alias, target)
}

// Templates returns the registered paths for bounded process telemetry.
func (m *Mux) Templates() []string {
	templates := make([]string, 0, len(m.routes))
	for _, route := range m.routes {
		templates = append(templates, route.path)
	}
	return templates
}

// Pattern resolves a registered template before authentication. Unmatched paths
// never become log fields; aliases and unsupported methods use the same routes.
func (m *Mux) Pattern(req *http.Request) string {
	path := req.URL.Path
	if len(m.aliases) > 0 {
		if target, ok := m.aliases[path]; ok {
			path = target
		}
	}
	var exact *exactEntry
	if entry := m.exact[path]; entry != nil {
		if entry.hasMethod(req.Method) {
			return entry.path
		}
		exact = entry
	}
	if len(m.bySegCount) == 0 && len(m.wildcards) == 0 {
		if exact != nil {
			return exact.path
		}
		return "unmatched"
	}
	var buf [16]string
	parts := splitPath(path, &buf)
	chosen, anyMethod := m.matchDynamic(req.Method, parts, exact != nil)
	if chosen != nil {
		return chosen.path
	}
	if exact != nil {
		return exact.path
	}
	if anyMethod != nil {
		return anyMethod.path
	}
	return "unmatched"
}

func (m *Mux) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Path
	if len(m.aliases) > 0 {
		if target, ok := m.aliases[path]; ok {
			path = target
		}
	}
	var exact *exactEntry
	if entry := m.exact[path]; entry != nil {
		if handler := entry.handlerFor(req.Method); handler != nil {
			handler(w, req)
			return
		}
		exact = entry
	}
	var chosen, anyMethod *route
	var buf [16]string
	var parts []string
	if len(m.bySegCount) > 0 || len(m.wildcards) > 0 {
		parts = splitPath(path, &buf)
		chosen, anyMethod = m.matchDynamic(req.Method, parts, exact != nil)
	}
	if chosen != nil {
		applyPathValues(req, chosen, path, parts)
		chosen.handler(w, req)
		return
	}
	var matched PathMatch
	if exact != nil {
		matched = PathMatch{exact.path, exact.handler}
	} else if anyMethod != nil {
		applyPathValues(req, anyMethod, path, parts)
		matched = PathMatch{anyMethod.path, anyMethod.handler}
	}
	if m.fallback != nil {
		m.fallback(w, req, matched)
	} else {
		http.NotFound(w, req)
	}
}

func parseSegments(path string) (segs []segment, specificity int, isStatic bool, hasWildcard bool) {
	raw := strings.Split(path, "/")
	segs = make([]segment, len(raw))
	isStatic = true
	for i, s := range raw {
		if !strings.HasPrefix(s, "{") {
			specificity++
		} else {
			// Any segment starting with '{' does not contribute to specificity,
			// so routes containing one cannot bypass dynamic tie-breaking via exact.
			isStatic = false
		}
		if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
			name := s[1 : len(s)-1]
			isWildcard := name == "path" && i == len(raw)-1
			if isWildcard {
				hasWildcard = true
			}
			segs[i] = segment{
				paramName:  name,
				isParam:    true,
				isWildcard: isWildcard,
			}
		} else {
			segs[i] = segment{
				literal: s,
			}
		}
	}
	return segs, specificity, isStatic, hasWildcard
}

// insertSorted inserts r into routes ordered by (specificity DESC, order ASC).
// Because r.order is strictly greater than all existing orders, r belongs
// immediately after all routes with specificity >= r.specificity.
func insertSorted(routes []route, r route) []route {
	i := len(routes)
	for i > 0 && r.specificity > routes[i-1].specificity {
		i--
	}
	routes = append(routes, route{})
	copy(routes[i+1:], routes[i:])
	routes[i] = r
	return routes
}

func isBetter(a, b *route) bool {
	return a.specificity > b.specificity || (a.specificity == b.specificity && a.order < b.order)
}

func splitPath(path string, buf *[16]string) []string {
	n := 0
	for {
		i := strings.IndexByte(path, '/')
		if i < 0 {
			if n < len(buf) {
				buf[n] = path
				return buf[:n+1]
			}
			out := make([]string, n+1)
			copy(out, buf[:])
			out[n] = path
			return out
		}
		if n < len(buf) {
			buf[n] = path[:i]
			n++
			path = path[i+1:]
			continue
		}
		extra := strings.Count(path, "/") + 1
		out := make([]string, n, n+extra)
		copy(out, buf[:])
		for {
			j := strings.IndexByte(path, '/')
			if j < 0 {
				return append(out, path)
			}
			out = append(out, path[:j])
			path = path[j+1:]
		}
	}
}

func (m *Mux) matchDynamic(method string, parts []string, exactFallback bool) (chosen, anyMethod *route) {
	if n := len(parts); n < len(m.bySegCount) {
		bucket := m.bySegCount[n]
		for i := range bucket {
			r := &bucket[i]
			if r.method == method {
				if matchFixed(r.segments, parts) {
					chosen = r
					break
				}
			} else if !exactFallback && anyMethod == nil {
				if matchFixed(r.segments, parts) {
					anyMethod = r
				}
			}
		}
	}
	if len(m.wildcards) > 0 && len(parts) >= m.minWildcardSegs {
		for i := range m.wildcards {
			w := &m.wildcards[i]
			if chosen != nil {
				if !isBetter(w, chosen) {
					break
				}
				if w.method != method || len(parts) < len(w.segments) {
					continue
				}
				if matchWildcard(w.segments, parts) {
					chosen = w
					break
				}
				continue
			}
			if w.method == method {
				if len(parts) >= len(w.segments) && matchWildcard(w.segments, parts) {
					chosen = w
					break
				}
			} else if !exactFallback && (anyMethod == nil || isBetter(w, anyMethod)) {
				if len(parts) >= len(w.segments) && matchWildcard(w.segments, parts) {
					anyMethod = w
				}
			}
		}
	}
	return chosen, anyMethod
}

func matchFixed(segs []segment, parts []string) bool {
	if len(segs) != len(parts) {
		return false
	}
	for i := len(segs) - 1; i >= 0; i-- {
		if !segs[i].isParam && segs[i].literal != parts[i] {
			return false
		}
	}
	return true
}

func matchWildcard(segs []segment, parts []string) bool {
	n := len(segs) - 1
	if n < 0 || len(parts) <= n {
		return false
	}
	prefix := parts[:n]
	for i := n - 1; i >= 0; i-- {
		if !segs[i].isParam && segs[i].literal != prefix[i] {
			return false
		}
	}
	return true
}

func applyPathValues(req *http.Request, r *route, path string, parts []string) {
	for i := range r.segments {
		seg := &r.segments[i]
		if !seg.isParam {
			continue
		}
		if seg.isWildcard {
			offset := 0
			for k := 0; k < i; k++ {
				offset += len(parts[k]) + 1
			}
			req.SetPathValue(seg.paramName, path[offset:])
			return
		}
		req.SetPathValue(seg.paramName, parts[i])
	}
}
