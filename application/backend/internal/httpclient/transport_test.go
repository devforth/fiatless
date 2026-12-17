package httpclient

import (
	"errors"
	"net"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Built fresh, a transport keeps every setting of net/http's DefaultTransport and adds this package's two; only the
// dialers are its own. Clone applies the HTTP/2 defaults a first request would (TLSClientConfig's NextProtos) to both.
func TestATransportKeepsTheDefaultTransportsSettings(t *testing.T) {
	want := http.DefaultTransport.(*http.Transport).Clone()
	want.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second}
	want.MaxResponseHeaderBytes = MaxResponseHeaderBytes
	got := NewTransport().Clone()
	wanted, built := reflect.ValueOf(want).Elem(), reflect.ValueOf(got).Elem()
	compared := 0
	for i := range wanted.NumField() {
		field := wanted.Type().Field(i)
		switch {
		case !field.IsExported() || strings.HasPrefix(field.Name, "Dial"):
			continue
		case field.Type.Kind() == reflect.Func:
			if wanted.Field(i).Pointer() != built.Field(i).Pointer() {
				t.Errorf("%s is not DefaultTransport's", field.Name)
			}
		case !reflect.DeepEqual(wanted.Field(i).Interface(), built.Field(i).Interface()):
			t.Errorf("%s = %#v, want DefaultTransport's %#v", field.Name, built.Field(i).Interface(),
				wanted.Field(i).Interface())
		}
		compared++
	}
	if compared < 20 || got.DialContext == nil {
		t.Fatalf("compared %d settings, dialer set %v: the walk saw no transport", compared, got.DialContext != nil)
	}
}

// Go dials https through a DialTLS ahead of DialContext, so a restricted transport takes none set on the global
// transport, whatever a dependency does to it. Not parallel: it changes http.DefaultTransport.
func TestARestrictedTransportTakesNoTLSDialerFromTheGlobalTransport(t *testing.T) {
	// By name: the field is deprecated, and naming it would put a hint in every editor.
	dialTLS := reflect.ValueOf(http.DefaultTransport.(*http.Transport)).Elem().FieldByName("DialTLS")
	saved := reflect.ValueOf(dialTLS.Interface())
	t.Cleanup(func() { dialTLS.Set(saved) })
	asked := make(chan string, 1)
	dialTLS.Set(reflect.ValueOf(func(_, address string) (net.Conn, error) {
		select {
		case asked <- address:
		default:
		}
		return nil, errors.New("dialled through the global transport's DialTLS")
	}))

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://127.0.0.1:9/", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := (&http.Client{Transport: NewRestrictedTransport(false), CheckRedirect: RefuseRedirect}).Do(request)
	if response != nil {
		_ = response.Body.Close()
	}
	if !errors.Is(err, ErrNonPublicAddress) || len(asked) != 0 {
		t.Fatalf("a private https target = %v, the global DialTLS asked for %d address(es); want ErrNonPublicAddress "+
			"before any dial", err, len(asked))
	}
}
