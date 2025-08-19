package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"
)

/*
INPUT SHAPE (matches your example)

{
  "services":[
    {
      "name":"dogService",
      "methods":[
        {
          "name":"add",
          "request":{ ... JSON Schema ... },
          "response":{ ... JSON Schema ... }
        }
      ]
    }
  ]
}
*/

type InputSpec struct {
	Services []SvcSpec `json:"services"`
}

type SvcSpec struct {
	Name    string       `json:"name"`
	Methods []MethodSpec `json:"methods"`
}

type MethodSpec struct {
	Name        string          `json:"name"`
	Doc         string          `json:"doc,omitempty"`
	RequestRaw  json.RawMessage `json:"request"`
	ResponseRaw json.RawMessage `json:"response"`
	// Filled after parsing:
	Request  *JSONSchema `json:"-"`
	Response *JSONSchema `json:"-"`
}

// Minimal JSON Schema (enough for this generator)
type JSONSchema struct {
	Type                 any                    `json:"type,omitempty"` // string | []string
	Name                 string                 `json:"name,omitempty"` // optional type name hint
	Description          string                 `json:"description,omitempty"`
	Properties           map[string]*JSONSchema `json:"properties,omitempty"`
	Items                *JSONSchema            `json:"items,omitempty"`
	Required             []string               `json:"required,omitempty"`
	AdditionalProperties any                    `json:"additionalProperties,omitempty"` // bool | schema-object
	Enum                 []any                  `json:"enum,omitempty"`
	Format               string                 `json:"format,omitempty"`
	// raw catch-all for heuristic fixups
	// (unused here; parse happens from maps)
}

/*** ---------- Utilities ---------- ***/

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "wsrpcgen:", msg)
	os.Exit(1)
}
func must(err error) {
	if err != nil {
		fail(err.Error())
	}
}
func exportName(s string) string {
	if s == "" {
		return s
	}
	parts := strings.FieldsFunc(s, func(r rune) bool {
		if r >= 'a' && r <= 'z' {
			return false
		}
		if r >= 'A' && r <= 'Z' {
			return false
		}
		if r >= '0' && r <= '9' {
			return false
		}
		return true
	})
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	out := strings.Join(parts, "")
	if len(out) > 0 && out[0] >= '0' && out[0] <= '9' {
		out = "N" + out
	}
	return out
}
func pkgNameFromService(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == ' ':
			b.WriteRune('_')
		case r == '.':
			// skip dots
		}
	}
	out := b.String()
	if out == "" {
		return "svc"
	}
	if out[0] >= '0' && out[0] <= '9' {
		return "svc_" + out
	}
	return out
}
func schemaType(t any) string {
	switch v := t.(type) {
	case string:
		return strings.ToLower(v)
	case []any:
		if len(v) == 0 {
			return ""
		}
		if s, ok := v[0].(string); ok {
			return strings.ToLower(s)
		}
		return ""
	default:
		return ""
	}
}

func isKnownSchemaKey(k string) bool {
	switch k {
	case "type", "name", "description", "properties", "items", "required", "additionalProperties", "enum", "format":
		return true
	default:
		return false
	}
}

/*** ---------- Schema parsing with fixups ---------- ***/

// parseSchema accepts raw JSON and returns a normalized JSONSchema.
// It also handles “loose object” shapes like:
//
//	"success": { "message": { "type":"string" } }
//
// by promoting that to: { "type":"object", "properties":{ "message": {...} } }
func parseSchema(raw json.RawMessage) *JSONSchema {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	// First look at the raw as a map
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		// assume simple literal? fallback to "any"
		return &JSONSchema{Type: "any"}
	}

	// If it doesn't have obvious schema keys, treat it as "loose object" (properties map)
	hasSchemaKey := false
	for k := range m {
		if isKnownSchemaKey(k) {
			hasSchemaKey = true
			break
		}
	}
	if !hasSchemaKey {
		// each key is a property -> object
		props := map[string]*JSONSchema{}
		for k, v := range m {
			bs, _ := json.Marshal(v)
			props[k] = parseSchema(bs)
		}
		return &JSONSchema{Type: "object", Properties: props}
	}

	// Unmarshal into JSONSchema for known fields
	var s JSONSchema
	_ = json.Unmarshal(raw, &s)

	// Normalize "properties": each value can itself be loose
	if v, ok := m["properties"].(map[string]any); ok {
		s.Properties = map[string]*JSONSchema{}
		for k, v2 := range v {
			bs, _ := json.Marshal(v2)
			s.Properties[k] = parseSchema(bs)
		}
	}

	// If declared as object but still no properties, check if there are stray keys to treat as properties
	if schemaType(s.Type) == "object" && (s.Properties == nil || len(s.Properties) == 0) {
		props := map[string]*JSONSchema{}
		for k, v := range m {
			if isKnownSchemaKey(k) {
				continue
			}
			bs, _ := json.Marshal(v)
			props[k] = parseSchema(bs)
		}
		if len(props) > 0 {
			s.Properties = props
		}
	}

	return &s
}

/*** ---------- Go type synthesis ---------- ***/

type Field struct {
	Name     string
	JSONName string
	TypeExpr string
	Required bool
	Doc      string
}

func goTypeExpr(s *JSONSchema, nameHint string) (string, []Field) {
	if s == nil {
		return "any", nil
	}
	switch schemaType(s.Type) {
	case "string":
		return "string", nil
	case "boolean":
		return "bool", nil
	case "integer":
		// could use format to refine to int64
		return "int", nil
	case "number":
		return "float64", nil
	case "array":
		if s.Items == nil {
			return "[]any", nil
		}
		elem, _ := goTypeExpr(s.Items, nameHint+"Item")
		return "[]" + elem, nil
	case "object":
		// If no explicit properties but additionalProperties is present -> map
		if (s.Properties == nil || len(s.Properties) == 0) && s.AdditionalProperties != nil {
			switch ap := s.AdditionalProperties.(type) {
			case bool:
				if ap {
					return "map[string]any", nil
				}
			case map[string]any:
				bs, _ := json.Marshal(ap)
				apSchema := parseSchema(bs)
				elem, _ := goTypeExpr(apSchema, nameHint+"Value")
				return "map[string]" + elem, nil
			}
		}
		// otherwise build an inline struct
		reqSet := map[string]bool{}
		for _, r := range s.Required {
			reqSet[r] = true
		}
		// stable order
		keys := make([]string, 0, len(s.Properties))
		for k := range s.Properties {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var fields []Field
		var buf bytes.Buffer
		buf.WriteString("struct {\n")
		for _, k := range keys {
			prop := s.Properties[k]
			ft, _ := goTypeExpr(prop, nameHint+exportName(k))
			f := Field{
				Name:     exportName(k),
				JSONName: k,
				TypeExpr: ft,
				Required: reqSet[k],
				Doc:      prop.Description,
			}
			fields = append(fields, f)
			if f.Doc != "" {
				buf.WriteString("// " + f.Doc + "\n")
			}
			buf.WriteString(fmt.Sprintf("\t%s %s `json:\"%s", f.Name, f.TypeExpr, f.JSONName))
			if !f.Required {
				buf.WriteString(",omitempty")
			}
			buf.WriteString("\"`\n")
		}
		buf.WriteString("}")
		return buf.String(), fields
	default:
		return "any", nil
	}
}

/*** ---------- Templates ---------- ***/

var protocolTpl = template.Must(template.New("protocol.go").Parse(`// Code generated by wsrpcgen; DO NOT EDIT.
package {{.Pkg}}

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

// Frame is the envelope exchanged over the WebSocket.
type Frame struct {
	ID      string          ` + "`json:\"id\"`" + `
	Type    string          ` + "`json:\"type\"`" + ` // "req" | "res"
	Method  string          ` + "`json:\"method,omitempty\"`" + `
	Error   *string         ` + "`json:\"error,omitempty\"`" + `
	Payload json.RawMessage ` + "`json:\"payload,omitempty\"`" + `
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// Conn wraps a gorilla/websocket connection with helpers.
type Conn struct {
	ws *websocket.Conn
}

// NewClientConn dials a WebSocket URL and returns a Conn.
func NewClientConn(ctx context.Context, url string, hdr http.Header) (*Conn, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	ws, _, err := dialer.DialContext(ctx, url, hdr)
	if err != nil { return nil, err }
	return &Conn{ws: ws}, nil
}

// NewServerConn upgrades an HTTP request to a WebSocket and returns a Conn.
func NewServerConn(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil { return nil, err }
	return &Conn{ws: ws}, nil
}

func (c *Conn) Close() error { return c.ws.Close() }
func (c *Conn) Send(frame Frame) error { return c.ws.WriteJSON(frame) }
func (c *Conn) Read() (Frame, error) {
	var f Frame
	err := c.ws.ReadJSON(&f)
	return f, err
}
`))

var messagesTpl = template.Must(template.New("messages.go").Parse(`// Code generated by wsrpcgen; DO NOT EDIT.
package {{.Pkg}}

{{range .Methods}}
// {{.Name}} request/response types.
type {{.ReqTypeName}} {{.ReqDecl}}
type {{.ResTypeName}} {{.ResDecl}}
{{end}}
`))

var clientTpl = template.Must(template.New("client.go").Parse(`// Code generated by wsrpcgen; DO NOT EDIT.
package {{.Pkg}}

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Client is a typed client for {{.Service}} over WebSocket.
type Client struct {
	conn    *Conn
	pending sync.Map // id -> chan Frame
}

// Dial opens a client connection to the server at url.
func Dial(ctx context.Context, url string, hdr http.Header) (*Client, error) {
	conn, err := NewClientConn(ctx, url, hdr)
	if err != nil { return nil, err }
	c := &Client{conn: conn}
	go c.readLoop()
	return c, nil
}

func (c *Client) Close() error { return c.conn.Close() }

func (c *Client) readLoop() {
	for {
		f, err := c.conn.Read()
		if err != nil {
			// propagate error to all waiters
			c.pending.Range(func(key, value any) bool {
				ch := value.(chan Frame)
				close(ch)
				return true
			})
			return
		}
		if f.Type == "res" {
			if v, ok := c.pending.LoadAndDelete(f.ID); ok {
				ch := v.(chan Frame)
				ch <- f
				close(ch)
			}
		}
	}
}

func (c *Client) call(ctx context.Context, method string, req any, res any) error {
	id := uuid.NewString()
	rawReq, err := json.Marshal(req)
	if err != nil { return err }

	ch := make(chan Frame, 1)
	c.pending.Store(id, ch)
	defer c.pending.Delete(id)

	if err := c.conn.Send(Frame{
		ID: id, Type: "req", Method: method, Payload: rawReq,
	}); err != nil {
		return err
	}

	select {
	case f, ok := <-ch:
		if !ok {
			return errors.New("connection closed")
		}
		if f.Error != nil {
			return fmt.Errorf("remote error: %s", *f.Error)
		}
		if res != nil && len(f.Payload) > 0 {
			if err := json.Unmarshal(f.Payload, res); err != nil {
				return err
			}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(30 * time.Second):
		return errors.New("timeout")
	}
}

{{range .Methods}}
func (c *Client) {{.Name}}(ctx context.Context, req *{{.ReqTypeName}}) (*{{.ResTypeName}}, error) {
	var out {{.ResTypeName}}
	if err := c.call(ctx, "{{.WireName}}", req, &out); err != nil { return nil, err }
	return &out, nil
}
{{end}}
`))

var serverTpl = template.Must(template.New("server.go").Parse(`// Code generated by wsrpcgen; DO NOT EDIT.
package {{.Pkg}}

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// {{.Service}}Server defines the implementation interface.
type {{.Service}}Server interface {
{{range .Methods}}	{{.Name}}(ctx context.Context, req *{{.ReqTypeName}}) (*{{.ResTypeName}}, error)
{{end}}}

// ServeWS upgrades and serves a single WebSocket session for {{.Service}}.
func ServeWS(w http.ResponseWriter, r *http.Request, impl {{.Service}}Server) error {
	conn, err := NewServerConn(w, r)
	if err != nil { return err }
	defer conn.Close()

	for {
		frame, err := conn.Read()
		if err != nil { return err }
		if frame.Type != "req" { continue }
		method := frame.Method
		id := frame.ID

		handle := func(res any, callErr error) error {
			if callErr != nil {
				msg := callErr.Error()
				return conn.Send(Frame{ID: id, Type: "res", Error: &msg})
			}
			raw, err := json.Marshal(res)
			if err != nil { return err }
			return conn.Send(Frame{ID: id, Type: "res", Payload: raw})
		}

		switch method {
		{{range .Methods}}case "{{.WireName}}":
			var req {{.ReqTypeName}}
			if err := json.Unmarshal(frame.Payload, &req); err != nil {
				_ = handle(nil, fmt.Errorf("bad request: %w", err))
				continue
			}
			resp, err := impl.{{.Name}}(r.Context(), &req)
			_ = handle(resp, err)
		{{end}}default:
			msg := "method not found: " + method
			_ = conn.Send(Frame{ID: id, Type: "res", Error: &msg})
		}
	}
}
`))

/*** ---------- Codegen driver ---------- ***/

type methodView struct {
	Name        string // exported method name (e.g., Add)
	WireName    string // original method name on the wire (e.g., "add")
	ReqTypeName string // e.g., AddReq (or AddRequest)
	ResTypeName string // e.g., AddResp (or AddResponse)
	ReqDecl     string // inline type body, e.g., "struct { ... }"
	ResDecl     string
}

type svcView struct {
	Pkg     string
	Service string
	Methods []methodView
}

func main() {
	in := flag.String("in", "", "path to input JSON spec")
	out := flag.String("out", "", "output directory (packages will be created per service)")
	flag.Parse()
	if *in == "" || *out == "" {
		fail("usage: wsrpcgen -in schema.json -out ./gen")
	}

	var spec InputSpec
	raw, err := os.ReadFile(*in)
	must(err)
	must(json.Unmarshal(raw, &spec))
	if len(spec.Services) == 0 {
		fail("no services found")
	}

	// parse & normalize method schemas
	for si := range spec.Services {
		for mi := range spec.Services[si].Methods {
			m := &spec.Services[si].Methods[mi]
			m.Request = parseSchema(m.RequestRaw)
			m.Response = parseSchema(m.ResponseRaw)
		}
	}

	// generate each service as its own package
	for _, svc := range spec.Services {
		pkg := pkgNameFromService(svc.Name)
		view := svcView{
			Pkg:     pkg,
			Service: exportName(svc.Name),
		}

		// stable method order by wire name
		sort.Slice(svc.Methods, func(i, j int) bool { return svc.Methods[i].Name < svc.Methods[j].Name })

		for _, m := range svc.Methods {
			reqDecl, _ := goTypeExpr(m.Request, exportName(m.Name)+"Request")
			resDecl, _ := goTypeExpr(m.Response, exportName(m.Name)+"Response")

			// choose type names (prefer schema.name if provided)
			reqType := exportName(m.Name) + "Request"
			resType := exportName(m.Name) + "Response"
			if m.Request != nil && m.Request.Name != "" {
				reqType = exportName(m.Request.Name)
			}
			if m.Response != nil && m.Response.Name != "" {
				resType = exportName(m.Response.Name)
			}

			view.Methods = append(view.Methods, methodView{
				Name:        exportName(m.Name), // exported method
				WireName:    m.Name,             // keep original on the wire
				ReqTypeName: reqType,
				ResTypeName: resType,
				ReqDecl:     reqDecl,
				ResDecl:     resDecl,
			})
		}

		// write files
		dir := filepath.Join(*out, pkg)
		must(os.MkdirAll(dir, 0o755))

		writeGo := func(name string, src []byte) {
			if fsrc, err := format.Source(src); err == nil {
				src = fsrc
			}
			must(os.WriteFile(filepath.Join(dir, name), src, 0o644))
		}

		// messages.go
		var buf bytes.Buffer
		must(messagesTpl.Execute(&buf, view))
		writeGo("messages.go", buf.Bytes())

		// protocol.go
		buf.Reset()
		must(protocolTpl.Execute(&buf, view))
		writeGo("protocol.go", buf.Bytes())

		// client.go
		buf.Reset()
		must(clientTpl.Execute(&buf, view))
		writeGo("client.go", buf.Bytes())

		// server.go
		buf.Reset()
		must(serverTpl.Execute(&buf, view))
		writeGo("server.go", buf.Bytes())
	}

	fmt.Println("Generated WebSocket RPC stubs in", *out)
}
