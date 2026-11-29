package service

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felixge/httpsnoop"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/seriouscoder43/webshot/internal/api"
	"github.com/seriouscoder43/webshot/internal/api/common"
	"github.com/seriouscoder43/webshot/internal/link"
	"github.com/seriouscoder43/webshot/internal/storage"
	"github.com/seriouscoder43/webshot/internal/store"
	"github.com/seriouscoder43/webshot/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/text/unicode/norm"
)

func jsonResponse(
	w http.ResponseWriter,
	status int,
	value any,
) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if err := json.MarshalWrite(w, value); err != nil {
		slog.Debug(
			"write response",
			"error",
			err,
		)
	}
}

func fail(
	w http.ResponseWriter,
	status int,
	message string,
) {
	jsonResponse(
		w,
		status,
		store.Error(message),
	)
}

func (s *Service) internalError(
	ctx context.Context,
	w http.ResponseWriter,
	err error,
) {
	telemetry.Fail(trace.SpanFromContext(ctx), err)
	s.Error(
		ctx,
		"http",
		"request",
		err,
	)
	fail(
		w,
		500,
		"internal server error",
	)
}

func jobDTO(j *store.Job) api.CaptureJob {
	v := api.CaptureJob{
		Uuid:            j.ID,
		Link:            j.Link,
		Status:          api.CaptureJobStatus(j.Status),
		CreatedAt:       j.CreatedAt,
		StartedAt:       j.StartedAt,
		FinishedAt:      j.FinishedAt,
		ResultCreatedAt: j.ResultCreatedAt,
	}

	if j.Error != nil {
		v.Error = &common.ErrorEnvelope{Error: j.Error.Error}
	}

	if j.Result != nil {
		v.Result = &api.UuidWithTimeLink{
			Uuid:      j.Result.ID,
			CreatedAt: j.Result.CreatedAt,
			Link:      j.Result.Link,
		}
	}

	return v
}

func optional(s string) *string {
	if s == "" {
		return nil
	}

	return &s
}

func (s *Service) bodyLink(
	w http.ResponseWriter,
	r *http.Request,
) (link.Link, bool) {
	b, err := io.ReadAll(http.MaxBytesReader(
		w,
		r.Body,
		65536,
	))
	if err != nil || !utf8.Valid(b) {
		fail(
			w,
			400,
			"invalid request body",
		)

		return link.Link{}, false
	}

	b = norm.NFC.Bytes(b)
	// Check presence before decoding the Go string so missing and null links
	// are reported as invalid request bodies.
	var required map[string]jsontext.Value

	if json.Unmarshal(b, &required) != nil || required["link"] == nil ||
		bytes.Equal(required["link"], []byte("null")) {
		fail(
			w,
			400,
			"invalid request body",
		)

		return link.Link{}, false
	}

	var v api.CreateCaptureRequest

	if json.Unmarshal(
		b,
		&v,
		json.RejectUnknownMembers(true),
	) != nil {
		fail(
			w,
			400,
			"invalid request body",
		)

		return link.Link{}, false
	}

	l, err := link.Parse(v.Link, s.Config.URLBytesMax)
	if err != nil {
		fail(
			w,
			400,
			"invalid parameter",
		)

		return l, false
	}

	return l, true
}

func (s *Service) queryLink(
	w http.ResponseWriter,
	r *http.Request,
	name string,
) (link.Link, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		fail(
			w,
			400,
			name+": missing parameter",
		)

		return link.Link{}, false
	}

	l, err := link.Parse(raw, s.Config.URLBytesMax)
	if err != nil {
		fail(
			w,
			400,
			name+": invalid parameter",
		)

		return l, false
	}

	return l, true
}

func parseID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	raw := r.PathValue("uuid")
	id, err := uuid.Parse(raw)
	if err != nil || len(raw) != 36 {
		fail(
			w,
			400,
			"uuid: invalid parameter",
		)

		return uuid.Nil(), false
	}

	return id, true
}

// Handlers returns the public and admin handlers in listener order. Policy
// mutations, metrics, and readiness are registered on the admin listener.
func (s *Service) Handlers() (http.Handler, http.Handler) {
	public, admin := http.NewServeMux(), http.NewServeMux()
	public.HandleFunc("POST /v1/capture", s.create)
	public.HandleFunc("GET /v1/capture", s.list)
	public.HandleFunc("GET /v1/capture/prefix", s.listPrefix)
	public.HandleFunc("GET /v1/capture/jobs/{uuid}", s.job)
	public.HandleFunc("GET /v1/capture/{uuid}", s.capture)
	public.HandleFunc(
		"GET /vendor/replaywebpage/replay/{uuid}",
		s.replay,
	)

	for _, action := range []string{
		"allowlist/check",
		"allowlist/add",
		"allowlist/remove",
		"denylist/check",
		"denylist/deny-and-purge",
	} {
		admin.HandleFunc("POST /v1/"+action, s.policy(action))
	}

	admin.Handle(
		"GET /service/monitor",
		promhttp.HandlerFor(s.Registry, promhttp.HandlerOpts{}),
	)
	admin.HandleFunc(
		"GET /health/ready",
		func(w http.ResponseWriter, r *http.Request) {
			if err := s.DB.Capture.Ping(r.Context()); err != nil {
				s.internalError(r.Context(), w, err)

				return
			}

			if err := s.DB.Shared.Ping(r.Context()); err != nil {
				s.internalError(r.Context(), w, err)

				return
			}

			w.WriteHeader(204)
		},
	)
	assets := s.Config.AssetsDir

	for _, mux := range []*http.ServeMux{
		public,
		admin,
	} {
		mux.Handle(
			"GET /rapidoc-assets/",
			http.StripPrefix(
				"/rapidoc-assets/",
				http.FileServer(http.Dir(filepath.Join(assets, "rapidoc"))),
			),
		)
		mux.Handle(
			"GET /openapi/common/",
			http.StripPrefix(
				"/openapi/common/",
				http.FileServer(http.Dir(filepath.Join(assets, "schema/common"))),
			),
		)
	}

	public.Handle(
		"GET /openapi/public/",
		http.StripPrefix(
			"/openapi/public/",
			http.FileServer(http.Dir(filepath.Join(assets, "schema/public"))),
		),
	)
	admin.Handle(
		"GET /openapi/admin/",
		http.StripPrefix(
			"/openapi/admin/",
			http.FileServer(http.Dir(filepath.Join(assets, "schema/admin"))),
		),
	)
	public.Handle(
		"GET /vendor/",
		http.StripPrefix(
			"/vendor/",
			http.FileServer(http.Dir(filepath.Join(assets, "web_ui/vendor"))),
		),
	)

	for _, p := range []string{
		"/",
		"/index.html",
		"/style.css",
	} {
		pattern := p

		if p == "/" {
			pattern = "/{$}"
		}

		public.HandleFunc(
			"GET "+pattern,
			func(w http.ResponseWriter, r *http.Request) {
				name := p
				if name == "/" {
					name = "/index.html"
				}

				http.ServeFile(
					w,
					r,
					filepath.Join(
						assets,
						"web_ui",
						name,
					),
				)
			},
		)
	}

	public.HandleFunc("GET /rapidoc", docs("public"))
	admin.HandleFunc("GET /rapidoc", docs("admin"))

	return s.middleware(public), s.middleware(admin)
}

func docs(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(
			w,
			`<!doctype html><html><head><title>Webshot API</title>`+
				`<script type="module" src="/rapidoc-assets/rapidoc-min.js"></script>`+
				`</head><body><rapi-doc spec-url="/openapi/%s/webshot.yaml">`+
				`</rapi-doc></body></html>`,
			kind,
		)
	}
}

// middleware gives each listener its own request limit and assigns deadlines
// by route. The request slot is returned even when a handler panics.
func (s *Service) middleware(next *http.ServeMux) http.Handler {
	slots := make(chan struct{}, s.Config.MaxRequests)

	return http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			// Use the route template to keep span names bounded across requests.
			_, pattern := next.Handler(r)
			route := pattern

			if _, path, ok := strings.Cut(pattern, " "); ok {
				route = path
			}

			name := r.Method

			if route != "" {
				name += " " + route
			}

			ctx := (propagation.TraceContext{}).Extract(
				r.Context(),
				propagation.HeaderCarrier(r.Header),
			)
			ctx, span := s.tracer.Start(
				ctx,
				name,
				trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(
					attribute.String("http.request.method", r.Method),
					attribute.String("http.route", route),
				),
			)
			defer span.End()

			r = r.WithContext(ctx)
			metrics := httpsnoop.Metrics{Code: http.StatusOK}
			defer func() {
				span.SetAttributes(attribute.Int("http.response.status_code", metrics.Code))

				if metrics.Code >= 500 {
					span.SetStatus(codes.Error, "HTTP server error")
				}

				slog.InfoContext(
					ctx,
					"HTTP request",
					"method",
					r.Method,
					"route",
					route,
					"status",
					metrics.Code,
					"duration_ms",
					metrics.Duration.Milliseconds(),
				)
			}()

			metrics.CaptureMetrics(
				w,
				func(w http.ResponseWriter) {
					defer func() {
						if v := recover(); v != nil {
							span.SetStatus(codes.Error, "HTTP panic")
							slog.ErrorContext(
								ctx,
								"HTTP panic",
								"panic",
								v,
							)
							fail(
								w,
								500,
								"internal server error",
							)
						}
					}()

					select {
					case slots <- struct{}{}:
						defer func() {
							<-slots
						}()
					default:
						fail(
							w,
							429,
							"too many requests",
						)
						return
					}

					timeout := 10 * time.Second

					if r.URL.Path == "/v1/capture" {
						timeout = time.Minute
					} else if strings.HasPrefix(r.URL.Path, "/v1/capture/jobs/") {
						timeout = 5 * time.Second
					} else if strings.HasPrefix(r.URL.Path, "/v1/allowlist/") ||
						r.URL.Path == "/v1/denylist/check" {
						timeout = 2 * time.Second
					}

					ctx, cancel := context.WithTimeout(r.Context(), timeout)
					defer cancel()

					next.ServeHTTP(w, r.WithContext(ctx))
				},
			)
		},
	)
}

func (s *Service) create(w http.ResponseWriter, r *http.Request) {
	l, ok := s.bodyLink(w, r)
	if !ok {
		return
	}

	reason, err := s.DB.Policy(
		r.Context(),
		l.Prefix(),
		s.Config.AllowlistOnly,
	)
	if err != nil {
		s.internalError(r.Context(), w, err)

		return
	}

	if reason != "" {
		fail(
			w,
			403,
			reason,
		)

		return
	}

	j, err := s.Create(r.Context(), l)
	if errors.Is(err, store.ErrQueueFull) {
		fail(w, 429, "capture queue is full")
		return
	}

	if err != nil {
		s.internalError(r.Context(), w, err)

		return
	}

	jsonResponse(
		w,
		202,
		jobDTO(j),
	)
}

func (s *Service) list(w http.ResponseWriter, r *http.Request) {
	l, ok := s.queryLink(
		w,
		r,
		"link",
	)
	if !ok {
		return
	}

	p, err := s.DB.LinkPage(
		r.Context(),
		l.Key,
		r.URL.Query().Get("page_token"),
		s.Config.Captures.PageMax,
	)
	if err != nil {
		s.pageError(r.Context(), w, err)

		return
	}

	out := api.PagedFindCapturesByLinkResponse{
		Items:             []api.UuidWithTime{},
		NextPageToken:     optional(p.Next),
		PreviousPageToken: optional(p.Previous),
	}

	for _, c := range p.Items {
		out.Items = append(
			out.Items,
			api.UuidWithTime{
				Uuid:      c.ID,
				CreatedAt: c.CreatedAt,
			},
		)
	}

	jsonResponse(
		w,
		200,
		out,
	)
}

func (s *Service) listPrefix(w http.ResponseWriter, r *http.Request) {
	l, ok := s.queryLink(
		w,
		r,
		"prefix",
	)
	if !ok {
		return
	}

	p, err := s.DB.PrefixPage(
		r.Context(),
		l.Key,
		r.URL.Query().Get("page_token"),
		s.Config.Captures.LinksPerPageMax,
		s.Config.Captures.PerLinkMax,
	)
	if err != nil {
		s.pageError(r.Context(), w, err)

		return
	}

	out := api.PagedFindCapturesByPrefixResponse{
		Items:             []api.UuidWithTimeLink{},
		NextPageToken:     optional(p.Next),
		PreviousPageToken: optional(p.Previous),
	}

	for _, c := range p.Items {
		out.Items = append(
			out.Items,
			api.UuidWithTimeLink{
				Uuid:      c.ID,
				CreatedAt: c.CreatedAt,
				Link:      c.Link,
			},
		)
	}

	jsonResponse(
		w,
		200,
		out,
	)
}

func (s *Service) pageError(
	ctx context.Context,
	w http.ResponseWriter,
	err error,
) {
	if errors.Is(err, store.ErrCursor) {
		fail(
			w,
			400,
			"page_token: invalid page_token",
		)
	} else {
		s.internalError(ctx, w, err)
	}
}

func (s *Service) job(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}

	j, err := s.DB.Job(r.Context(), id)
	if err != nil {
		s.internalError(r.Context(), w, err)

		return
	}

	if j == nil {
		fail(
			w,
			404,
			"job not found",
		)

		return
	}

	jsonResponse(
		w,
		200,
		jobDTO(j),
	)
}

func (s *Service) capture(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}

	c, err := s.DB.ByID(r.Context(), id)
	if err != nil {
		s.internalError(r.Context(), w, err)

		return
	}

	if c == nil {
		fail(
			w,
			404,
			"capture not found",
		)

		return
	}

	storageURL, err := storage.DownloadURL(
		s.Config,
		r,
		id,
	)
	if err != nil {
		s.internalError(r.Context(), w, err)

		return
	}

	jsonResponse(
		w,
		200,
		api.CaptureDetails{
			Uuid:       id,
			CreatedAt:  c.CreatedAt,
			Link:       c.Link,
			StorageUrl: storageURL,
		},
	)
}

func (s *Service) replay(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	failHTML := func(status int, message string) {
		w.WriteHeader(status)
		fmt.Fprintf(
			w,
			"<!doctype html><html><body><pre>%s</pre></body></html>",
			html.EscapeString(message),
		)
	}
	id, err := uuid.Parse(r.PathValue("uuid"))
	if err != nil || len(r.PathValue("uuid")) != 36 {
		failHTML(400, "uuid: invalid parameter")

		return
	}

	c, err := s.DB.ByID(r.Context(), id)
	if err != nil {
		failHTML(500, "internal server error")

		return
	}

	if c == nil {
		failHTML(404, "capture not found")

		return
	}

	storageURL, err := storage.DownloadURL(
		s.Config,
		r,
		id,
	)
	if err != nil {
		failHTML(500, "internal server error")

		return
	}

	// The replay viewer reads the archive URL from the query and the target
	// URL from the browser fragment.
	w.Header().Set(
		"Location",
		"/vendor/replaywebpage/index.html?source="+url.QueryEscape(storageURL)+
			"#url="+
			url.QueryEscape(c.ReplayURL),
	)
	w.WriteHeader(302)
}

func (s *Service) policy(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		l, ok := s.bodyLink(w, r)
		if !ok {
			return
		}

		var err error
		status := 204

		switch action {
		case "allowlist/check", "denylist/check":
			var listed bool
			listed, err = s.DB.Listed(
				r.Context(),
				l.Prefix(),
				action == "allowlist/check",
			)
			if (action == "allowlist/check" && !listed) ||
				(action == "denylist/check" && listed) {
				status = 403
			}
		case "allowlist/add":
			err = s.DB.AddPrefix(
				r.Context(),
				l.Prefix(),
				true,
			)
		case "allowlist/remove":
			err = s.DB.RemoveAllow(r.Context(), l.Prefix())
		case "denylist/deny-and-purge":
			err = s.Deny(r.Context(), l.Prefix())
			status = 202
		}

		if err != nil {
			s.internalError(r.Context(), w, err)

			return
		}

		w.WriteHeader(status)
	}
}
