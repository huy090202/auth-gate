package ssmx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

// newTestReader points a Reader at a fake SSM that answers each GetParameter
// after delay, with the value "v-<name>" or ParameterNotFound for "missing".
func newTestReader(t *testing.T, delay time.Duration) *Reader {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Name string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		if in.Name == "missing" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"ParameterNotFound","message":"nope"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Name": in.Name, "Value": "v-" + in.Name}})
	}))
	t.Cleanup(srv.Close)
	cfg := aws.Config{
		Region:       "eu-west-1",
		Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
		HTTPClient:   srv.Client(),
		BaseEndpoint: aws.String(srv.URL),
	}
	return &Reader{client: ssm.NewFromConfig(cfg)}
}

// Cold start reads several parameters; they must overlap, keep their order and
// name the failing parameter without leaking values.
func TestGetAllConcurrentAndOrdered(t *testing.T) {
	r := newTestReader(t, 100*time.Millisecond)
	start := time.Now()
	got, err := r.GetAll(context.Background(), "a", "b", "c")
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 250*time.Millisecond {
		t.Fatalf("reads were not concurrent: %v", took)
	}
	if strings.Join(got, ",") != "v-a,v-b,v-c" {
		t.Fatalf("got %v", got)
	}

	_, err = r.GetAll(context.Background(), "a", "missing")
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("want an error naming the parameter, got %v", err)
	}
}
