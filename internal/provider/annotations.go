package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// LoadBalancerClass selects the controller of this project for a Service
// with spec.loadBalancerClass. Services without a class go to the service
// controller of the cloud controller manager, when that controller runs.
const LoadBalancerClass = "contabo.com/load-balancer"

// Annotations of a Service of type LoadBalancer.
const (
	annotationPrefix = "load-balancer.contabo.com/"

	// AnnotationID adopts an existing load balancer by its id. The
	// controller never cancels an adopted load balancer. When the Service
	// goes away, the controller removes the servers of the load balancer.
	AnnotationID = annotationPrefix + "id"
	// AnnotationName sets the name of the load balancer. The default is
	// k8s-<cluster>-<namespace>-<service>.
	AnnotationName = annotationPrefix + "name"
	// AnnotationProtocol is TCP (the default), TLS, HTTP or HTTPS.
	AnnotationProtocol = annotationPrefix + "protocol"
	// AnnotationServicePort selects the port of the Service, by name or by
	// number, when the Service has more than 1 port. A load balancer has
	// only 1 port.
	AnnotationServicePort = annotationPrefix + "service-port"
	// AnnotationHostnames is a comma-separated list of host names. HTTPS
	// needs at least 1 host name. TLS accepts host names.
	AnnotationHostnames = annotationPrefix + "hostnames"
	// AnnotationRedirectHTTPToHTTPS is "true" or "false". Only HTTPS
	// accepts the redirect.
	AnnotationRedirectHTTPToHTTPS = annotationPrefix + "redirect-http-to-https"
	// AnnotationAlgorithm is round_robin (the default) or least_conn.
	AnnotationAlgorithm = annotationPrefix + "algorithm"
	// AnnotationBackendPort is node-port (the default), target-port or a
	// port number. With target-port, the load balancer sends the traffic
	// only to the nodes that have a ready endpoint of the Service, for
	// example pods in the host network. With a number, the load balancer
	// sends the traffic to that port of every selected node.
	AnnotationBackendPort = annotationPrefix + "backend-port"
	// AnnotationNodeSelector is a label selector. Only the nodes that
	// match become servers of the load balancer.
	AnnotationNodeSelector = annotationPrefix + "node-selector"
	// AnnotationCancelOnDelete is "true" (the default) or "false". With
	// "false", the controller removes the servers of the load balancer
	// when the Service goes away, and does not cancel the load balancer.
	AnnotationCancelOnDelete = annotationPrefix + "cancel-on-delete"
)

// Load balancer protocols and algorithms.
const (
	ProtocolHTTP  = "HTTP"
	ProtocolHTTPS = "HTTPS"
	ProtocolTCP   = "TCP"
	ProtocolTLS   = "TLS"

	AlgorithmRoundRobin = "round_robin"
	AlgorithmLeastConn  = "least_conn"

	backendNodePort   = "node-port"
	backendTargetPort = "target-port"

	maxServers   = 10
	maxHostnames = 16
	maxNameLen   = 64
)

var (
	validName     = regexp.MustCompile(`^[A-Za-z0-9 _-]{1,64}$`)
	notNameChars  = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
	validHostname = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
)

// serviceSettings are the settings that the annotations of a Service give.
type serviceSettings struct {
	adoptID        string
	name           string
	protocol       string
	servicePort    v1.ServicePort
	hostnames      []string
	redirect       bool
	algorithm      string
	backendMode    string
	backendPort    int
	nodeSelector   labels.Selector
	cancelOnDelete bool
}

// defaultLoadBalancerName returns k8s-<cluster>-<namespace>-<name>. The
// API accepts 64 characters at most, so a longer name ends in a hash.
func defaultLoadBalancerName(clusterName string, svc *v1.Service) string {
	name := strings.Join([]string{"k8s", clusterName, svc.Namespace, svc.Name}, "-")
	name = strings.Trim(notNameChars.ReplaceAllString(name, "-"), "-")
	if len(name) <= maxNameLen {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return strings.TrimRight(name[:maxNameLen-9], "-") + "-" + hex.EncodeToString(sum[:])[:8]
}

func boolAnnotation(svc *v1.Service, key string, fallback bool) (bool, error) {
	raw, ok := svc.Annotations[key]
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	value, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return fallback, fmt.Errorf("annotation %s: %q is not true or false", key, raw)
	}
	return value, nil
}

// parseServiceSettings reads and checks the annotations of a Service.
func parseServiceSettings(clusterName string, svc *v1.Service) (serviceSettings, error) {
	s := serviceSettings{
		adoptID:   strings.TrimSpace(svc.Annotations[AnnotationID]),
		name:      strings.TrimSpace(svc.Annotations[AnnotationName]),
		protocol:  strings.ToUpper(strings.TrimSpace(svc.Annotations[AnnotationProtocol])),
		algorithm: strings.TrimSpace(svc.Annotations[AnnotationAlgorithm]),
	}
	if s.name == "" {
		s.name = defaultLoadBalancerName(clusterName, svc)
	}
	if !validName.MatchString(s.name) {
		return s, fmt.Errorf("annotation %s: the name must have 1 to 64 letters, digits, spaces, underscores or hyphens", AnnotationName)
	}
	if s.protocol == "" {
		s.protocol = ProtocolTCP
	}
	switch s.protocol {
	case ProtocolHTTP, ProtocolHTTPS, ProtocolTCP, ProtocolTLS:
	default:
		return s, fmt.Errorf("annotation %s: %q is not HTTP, HTTPS, TCP or TLS", AnnotationProtocol, s.protocol)
	}
	if s.algorithm == "" {
		s.algorithm = AlgorithmRoundRobin
	}
	if s.algorithm != AlgorithmRoundRobin && s.algorithm != AlgorithmLeastConn {
		return s, fmt.Errorf("annotation %s: %q is not round_robin or least_conn", AnnotationAlgorithm, s.algorithm)
	}

	port, err := selectServicePort(svc)
	if err != nil {
		return s, err
	}
	s.servicePort = port
	if port.Port >= 19000 && port.Port <= 19003 {
		return s, fmt.Errorf("service port %d: the load balancer keeps the ports 19000 to 19003 for itself", port.Port)
	}

	for _, h := range strings.Split(svc.Annotations[AnnotationHostnames], ",") {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if !validHostname.MatchString(h) {
			return s, fmt.Errorf("annotation %s: %q is not a valid host name (wildcards are not allowed)", AnnotationHostnames, h)
		}
		if !containsString(s.hostnames, h) {
			s.hostnames = append(s.hostnames, h)
		}
	}
	sortStrings(s.hostnames)
	if len(s.hostnames) > maxHostnames {
		return s, fmt.Errorf("annotation %s: the load balancer accepts %d host names at most", AnnotationHostnames, maxHostnames)
	}
	if s.protocol == ProtocolHTTPS && len(s.hostnames) == 0 {
		return s, fmt.Errorf("annotation %s: the protocol HTTPS needs at least 1 host name", AnnotationHostnames)
	}
	if len(s.hostnames) > 0 && s.protocol != ProtocolHTTPS && s.protocol != ProtocolTLS {
		return s, fmt.Errorf("annotation %s: only the protocols HTTPS and TLS accept host names", AnnotationHostnames)
	}
	if s.redirect, err = boolAnnotation(svc, AnnotationRedirectHTTPToHTTPS, false); err != nil {
		return s, err
	}
	if s.redirect && s.protocol != ProtocolHTTPS {
		return s, fmt.Errorf("annotation %s: only the protocol HTTPS accepts the redirect", AnnotationRedirectHTTPToHTTPS)
	}
	if s.cancelOnDelete, err = boolAnnotation(svc, AnnotationCancelOnDelete, true); err != nil {
		return s, err
	}
	if s.adoptID != "" {
		s.cancelOnDelete = false
	}

	switch raw := strings.TrimSpace(svc.Annotations[AnnotationBackendPort]); raw {
	case "", backendNodePort:
		s.backendMode = backendNodePort
		if port.NodePort == 0 {
			return s, fmt.Errorf("service port %d has no node port; set spec.allocateLoadBalancerNodePorts to true or set annotation %s to target-port", port.Port, AnnotationBackendPort)
		}
		s.backendPort = int(port.NodePort)
	case backendTargetPort:
		s.backendMode = backendTargetPort
		if port.TargetPort.Type == intstr.Int {
			s.backendPort = port.TargetPort.IntValue()
		}
		if port.TargetPort.Type == intstr.Int && s.backendPort == 0 {
			s.backendPort = int(port.Port)
		}
	default:
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 65535 {
			return s, fmt.Errorf("annotation %s: %q is not node-port, target-port or a port number", AnnotationBackendPort, raw)
		}
		s.backendMode = "number"
		s.backendPort = n
	}

	if raw := strings.TrimSpace(svc.Annotations[AnnotationNodeSelector]); raw != "" {
		selector, err := labels.Parse(raw)
		if err != nil {
			return s, fmt.Errorf("annotation %s: %w", AnnotationNodeSelector, err)
		}
		s.nodeSelector = selector
	}
	return s, nil
}

// selectServicePort returns the 1 port of the Service, or the port that
// the service-port annotation names.
func selectServicePort(svc *v1.Service) (v1.ServicePort, error) {
	want := strings.TrimSpace(svc.Annotations[AnnotationServicePort])
	var match []v1.ServicePort
	for _, p := range svc.Spec.Ports {
		if want == "" || p.Name == want || strconv.Itoa(int(p.Port)) == want {
			match = append(match, p)
		}
	}
	switch {
	case len(match) == 0 && want != "":
		return v1.ServicePort{}, fmt.Errorf("annotation %s: the Service has no port %q", AnnotationServicePort, want)
	case len(match) == 0:
		return v1.ServicePort{}, fmt.Errorf("the Service has no port")
	case len(match) > 1:
		return v1.ServicePort{}, fmt.Errorf("a load balancer has only 1 port, but the Service has %d ports; set annotation %s", len(match), AnnotationServicePort)
	}
	if match[0].Protocol != "" && match[0].Protocol != v1.ProtocolTCP {
		return v1.ServicePort{}, fmt.Errorf("service port %d uses %s; the load balancer supports only TCP", match[0].Port, match[0].Protocol)
	}
	return match[0], nil
}

func containsString(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}
