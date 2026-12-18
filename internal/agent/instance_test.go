package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestInstanceTypeFromIMDSv2(t *testing.T) {
	imds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" && r.Header.Get("X-aws-ec2-metadata-token-ttl-seconds") != "":
			io.WriteString(w, "tok")
		case r.Header.Get("X-aws-ec2-metadata-token") != "tok":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/latest/meta-data/instance-type":
			io.WriteString(w, "t4g.small\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer imds.Close()
	got, err := InstanceType(context.Background(), imds.URL, nil)
	if err != nil || got != "t4g.small" {
		t.Errorf("instance type = %q, %v; want t4g.small", got, err)
	}
}

func TestInstanceTypeOffEC2(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	defer gone.Close()
	if got, err := InstanceType(context.Background(), gone.URL, nil); err == nil {
		t.Errorf("no metadata service gave %q, want an error", got)
	}
	junk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			io.WriteString(w, "tok")
			return
		}
		io.WriteString(w, "<html>captive portal</html>")
	}))
	defer junk.Close()
	if got, err := InstanceType(context.Background(), junk.URL, nil); err == nil {
		t.Errorf("a page that is not an instance type gave %q, want an error", got)
	}
}
