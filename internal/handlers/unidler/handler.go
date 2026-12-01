package unidler

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/go-logr/logr"
	"github.com/uselagoon/aergia-controller/internal/handlers/metrics"
	corev1 "k8s.io/api/core/v1"
	networkv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlClient "sigs.k8s.io/controller-runtime/pkg/client"
)

func (h *Unidler) ingressHandler(path string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := context.Background()
		opLog := h.Log.WithValues("custom-default-backend", "request")
		start := time.Now()
		if h.Debug {
			h.logHeaderSizes(opLog, r)
			h.logRequestDetails(opLog, r)
		}
		// if debug is enabled, then set the headers in the response too
		if os.Getenv("DEBUG") == "true" {
			w.Header().Set(FormatHeader, r.Header.Get(FormatHeader))
			w.Header().Set(CodeHeader, r.Header.Get(CodeHeader))
			w.Header().Set(ContentType, r.Header.Get(ContentType))
			w.Header().Set(OriginalURI, r.Header.Get(OriginalURI))
			w.Header().Set(Namespace, r.Header.Get(Namespace))
			w.Header().Set(IngressName, r.Header.Get(IngressName))
			w.Header().Set(ServiceName, r.Header.Get(ServiceName))
			w.Header().Set(ServicePort, r.Header.Get(ServicePort))
			w.Header().Set(RequestID, r.Header.Get(RequestID))
		}
		format := r.Header.Get(FormatHeader)
		if format == "" {
			format = "text/html"
		}

		// Browser may send a list of accepted formats, but we only want the first reported content type for the response
		if strings.Contains(format, ",") {
			format = strings.Split(format, ",")[0]
		}

		w.Header().Set(ContentType, format)
		w.Header().Set(AergiaHeader, "true")
		w.Header().Set(CacheControl, "private,no-store")

		errCode := r.Header.Get(CodeHeader)
		code, err := strconv.Atoi(errCode)
		if err != nil {
			code = h.DefaultHTTPResponseCode
		}
		ns := r.Header.Get(Namespace)
		ingressName := r.Header.Get(IngressName)
		hostname := ""
		nsParam := r.URL.Query().Get("namespace")
		if nsParam != "" {
			if h.Debug {
				opLog.Info(fmt.Sprintf("Namespace Param: %s", nsParam))
			}
			ns = nsParam
		}
		urlParam := r.URL.Query().Get("url")
		if urlParam != "" {
			url, err := url.Parse(urlParam)
			if err != nil {
				opLog.Info(fmt.Sprintf("URL Param err: %v", err))
			}
			if h.Debug {
				opLog.Info(fmt.Sprintf("URL Param: %s", urlParam))
			}
			hostname = url.Hostname()
		}
		// check if the namespace exists so we know this is somewhat legitimate request
		if ns != "" {
			namespace := &corev1.Namespace{}
			if err := h.Client.Get(ctx, types.NamespacedName{
				Name: ns,
			}, namespace); err != nil {
				opLog.Info(fmt.Sprintf("unable to get any namespaces: %v", err))
				w.WriteHeader(code)
				return
			}
			ingress := &networkv1.Ingress{}
			if ingressName != "" {
				if err := h.Client.Get(ctx, types.NamespacedName{
					Namespace: ns,
					Name:      ingressName,
				}, ingress); err != nil {
					opLog.Info(fmt.Sprintf("Unable to get the ingress %s in %s", ingressName, ns))
					w.WriteHeader(code)
					h.genericError(w, r, opLog, format, path, 400)
					h.setMetrics(r, start)
					return
				}
			} else {
				listOption := (&ctrlClient.ListOptions{}).ApplyOptions([]ctrlClient.ListOption{
					ctrlClient.InNamespace(ns),
				})
				ingresses := &networkv1.IngressList{}
				if err := h.Client.List(ctx, ingresses, listOption); err != nil {
					opLog.Info(fmt.Sprintf("Unable to get any ingress - %s", ns))
					w.WriteHeader(code)
					return
				}
				for _, ingressss := range ingresses.Items {
					for _, rule := range ingressss.Spec.Rules {
						if rule.Host == hostname {
							ingress = ingressss.DeepCopy()
						}
					}
				}
			}
			// if hmac verification is enabled, perform the verification of the request
			signedNamespace, verfied := h.verifyRequest(r, namespace, ingress)

			xForwardedFor := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
			trueClientIP := r.Header.Get("True-Client-IP")
			requestUserAgent := r.Header.Get("User-Agent")

			allowUnidle := h.checkAccess(namespace.Annotations, ingress.Annotations, requestUserAgent, trueClientIP, xForwardedFor)
			// then run checks to start to unidle the environment
			if allowUnidle {
				// if a namespace exists, it means that the custom-http-errors code is defined in the ingress object
				// so do something with that here, like kickstart the idler process to unidle targets
				if h.Debug {
					opLog.Info(fmt.Sprintf("Request for %s verfied: %t from xff:%s; tcip:%s; ua: %s, ", ns, verfied, xForwardedFor, trueClientIP, requestUserAgent))
				}

				file := fmt.Sprintf("%v/unidle.html", path)
				forceScaled := h.checkForceScaled(ctx, ns, opLog)
				if forceScaled {
					// if this has been force scaled, return the force scaled landing page
					file = fmt.Sprintf("%v/forced.html", path)
				} else {
					// only unidle environments that aren't force scaled
					// actually do the unidling here, lock to prevent multiple unidle operations from running
					if verfied {
						if h.Debug {
							opLog.Info(fmt.Sprintf("Request for %s verfied", ns))
						}
						metrics.AllowedRequests.Inc()
						w.Header().Set("X-Aergia-Allowed", "true")
						_, ok := h.Locks.Load(ns)
						if !ok {
							_, _ = h.Locks.LoadOrStore(ns, ns)
							if h.Debug {
								opLog.Info(fmt.Sprintf("Unidle request for %s verfied", ns))
							}
							go func() {
								if err := h.Unidle(ctx, namespace, opLog); err != nil {
									opLog.Info(fmt.Sprintf("Error unidling namespace %s - %v", namespace.Name, err))
								}
							}()
						}
					} else {
						metrics.VerificationRequired.Inc()
						w.Header().Set("X-Aergia-Verification-Required", "true")
					}
				}
				if h.Debug {
					opLog.Info(fmt.Sprintf("Serving custom error response for code %v and format %v from file %v", code, format, file))
				}
				// then return the unidle template to the user
				w.WriteHeader(code)
				tmpl := template.Must(template.ParseFiles(file))
				_ = tmpl.ExecuteTemplate(w, "base", pageData{
					ErrorCode:       strconv.Itoa(code),
					FormatHeader:    r.Header.Get(FormatHeader),
					CodeHeader:      r.Header.Get(CodeHeader),
					ContentType:     r.Header.Get(ContentType),
					OriginalURI:     r.Header.Get(OriginalURI),
					Namespace:       ns,
					IngressName:     ingress.Name,
					ServiceName:     r.Header.Get(ServiceName),
					ServicePort:     r.Header.Get(ServicePort),
					RequestID:       r.Header.Get(RequestID),
					RefreshInterval: h.RefreshInterval,
					Verifier:        signedNamespace,
				})
			} else {
				// respond with forbidden
				w.Header().Set("X-Aergia-Denied", "true")
				metrics.BlockedRequests.Inc()
				w.WriteHeader(code)
				h.genericError(w, r, opLog, format, path, 403)
			}
		} else {
			w.Header().Set("X-Aergia-Denied", "true")
			if h.Debug {
				w.Header().Set("X-Aergia-No-Namespace", "true")
				opLog.Info("No namespace found in request, serving generic error",
					"namespaceHeader", r.Header.Get(Namespace),
					"namespaceParam", nsParam,
					"urlParam", urlParam,
					"host", r.Host,
					"requestURI", r.RequestURI,
					"remoteAddr", r.RemoteAddr,
				)
			}
			metrics.NoNamespaceRequests.Inc()
			w.WriteHeader(code)
			h.genericError(w, r, opLog, format, path, code)
		}
		h.setMetrics(r, start)
	}
}

func (h *Unidler) genericError(w http.ResponseWriter, r *http.Request, opLog logr.Logger, format, path string, code int) {
	file := fmt.Sprintf("%v/error.html", path)
	if h.Debug {
		opLog.Info(fmt.Sprintf("Serving custom error response for code %v and format %v from file %v", code, format, file))
	}
	tmpl := template.Must(template.ParseFiles(file))
	_ = tmpl.ExecuteTemplate(w, "base", pageData{
		ErrorCode:       strconv.Itoa(code),
		ErrorMessage:    http.StatusText(code),
		FormatHeader:    r.Header.Get(FormatHeader),
		CodeHeader:      r.Header.Get(CodeHeader),
		ContentType:     r.Header.Get(ContentType),
		OriginalURI:     r.Header.Get(OriginalURI),
		Namespace:       r.Header.Get(Namespace),
		IngressName:     r.Header.Get(IngressName),
		ServiceName:     r.Header.Get(ServiceName),
		ServicePort:     r.Header.Get(ServicePort),
		RequestID:       r.Header.Get(RequestID),
		RefreshInterval: h.RefreshInterval,
	})
}

// handle verifying the namespace name is signed by our secret
func (h *Unidler) verifyRequest(r *http.Request, ns *corev1.Namespace, ingress *networkv1.Ingress) (string, bool) {
	if h.VerifiedUnidling {
		if val, ok := ingress.Annotations["idling.amazee.io/disable-request-verification"]; ok {
			t, _ := strconv.ParseBool(val)
			if t {
				return "", true
			}
			// otherwise fall through to namespace check
		}
		if val, ok := ns.Annotations["idling.amazee.io/disable-request-verification"]; ok {
			t, _ := strconv.ParseBool(val)
			if t {
				return "", true
			}
			// fall through to verify the request
		}
		// if hmac verification is enabled, perform the verification of the request
		signedNamespace := hmacSigner(ns.Name, []byte(h.VerifiedSecret))
		verifier := r.Header.Get(AergiaVerifier)
		metrics.VerificationRequests.Inc()
		return signedNamespace, hmacVerifier(ns.Name, verifier, []byte(h.VerifiedSecret))
	}
	return "", true
}

func (h *Unidler) setMetrics(r *http.Request, start time.Time) {
	duration := time.Since(start).Seconds()

	proto := strconv.Itoa(r.ProtoMajor)
	proto = fmt.Sprintf("%s.%s", proto, strconv.Itoa(r.ProtoMinor))

	metrics.RequestCount.WithLabelValues(proto).Inc()
	metrics.RequestDuration.WithLabelValues(proto).Observe(duration)
}

// logHeaderSizes logs request header size information to help identify requests
// that are approaching or exceeding the configured maximum header size.
func (h *Unidler) logHeaderSizes(opLog logr.Logger, r *http.Request) {
	// approximate the wire size: request line plus "Name: value\r\n" per header value
	total := len(r.Method) + len(r.RequestURI) + len(r.Proto) + 4
	largestName := ""
	largestSize := 0
	for name, values := range r.Header {
		size := 0
		for _, value := range values {
			size += len(name) + len(value) + 4
		}
		total += size
		if size > largestSize {
			largestSize = size
			largestName = name
		}
	}
	total += 2
	limit := h.MaxHeaderBytes
	if limit <= 0 {
		limit = http.DefaultMaxHeaderBytes
	}
	percent := total * 100 / limit
	logValues := []interface{}{
		"totalHeaderBytes", total,
		"maxHeaderBytes", limit,
		"percentOfLimit", percent,
		"headerCount", len(r.Header),
		"largestHeader", largestName,
		"largestHeaderBytes", largestSize,
		"requestURIBytes", len(r.RequestURI),
		"cookieBytes", len(r.Header.Get("Cookie")),
	}
	if percent >= 75 {
		opLog.Info("Request headers are close to or over the configured limit", logValues...)
		return
	}
	opLog.Info("Request header sizes", logValues...)
}

// logRequestDetails logs the request line, host, remote address and all request
// headers (sensitive values are redacted) to help work out where a request came from.
func (h *Unidler) logRequestDetails(opLog logr.Logger, r *http.Request) {
	headers := make(map[string]string, len(r.Header))
	for name, values := range r.Header {
		switch strings.ToLower(name) {
		case "cookie", "authorization", "proxy-authorization", "x-aergia-verifier":
			headers[name] = fmt.Sprintf("<redacted %d bytes>", len(strings.Join(values, ",")))
		default:
			headers[name] = strings.Join(values, ",")
		}
	}
	opLog.Info("Request details",
		"method", r.Method,
		"host", r.Host,
		"requestURI", r.RequestURI,
		"proto", r.Proto,
		"remoteAddr", r.RemoteAddr,
		"namespaceHeader", r.Header.Get(Namespace),
		"namespaceParam", r.URL.Query().Get("namespace"),
		"urlParam", r.URL.Query().Get("url"),
		"headers", headers,
	)
}
