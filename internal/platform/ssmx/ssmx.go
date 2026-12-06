// Package ssmx reads parameters from AWS Systems Manager Parameter Store.
package ssmx

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"golang.org/x/sync/errgroup"
)

// Reader reads parameters through one SSM client.
type Reader struct {
	client *ssm.Client
}

// NewReader returns a Reader that shares one SSM client across its reads.
func NewReader(cfg aws.Config) *Reader {
	return &Reader{client: ssm.NewFromConfig(cfg)}
}

// GetAll returns the decrypted values of names, in the order given. It reads
// them concurrently; a failure or an empty value is an error naming the
// parameter, never its value.
func (r *Reader) GetAll(ctx context.Context, names ...string) ([]string, error) {
	values := make([]string, len(names))
	g, ctx := errgroup.WithContext(ctx)
	for i, name := range names {
		g.Go(func() error {
			out, err := r.client.GetParameter(ctx, &ssm.GetParameterInput{
				Name:           aws.String(name),
				WithDecryption: aws.Bool(true),
			})
			if err != nil {
				return fmt.Errorf("ssmx: get %s: %w", name, err)
			}
			if out.Parameter == nil || out.Parameter.Value == nil || *out.Parameter.Value == "" {
				return fmt.Errorf("ssmx: parameter %s is empty", name)
			}
			values[i] = *out.Parameter.Value
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return values, nil
}

// GetSecureString returns the decrypted value of the parameter name.
func GetSecureString(ctx context.Context, cfg aws.Config, name string) (string, error) {
	v, err := NewReader(cfg).GetAll(ctx, name)
	if err != nil {
		return "", err
	}
	return v[0], nil
}
