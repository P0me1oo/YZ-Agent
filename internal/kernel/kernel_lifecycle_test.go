package kernel

import (
	"context"
	"errors"
	"testing"

	"github.com/P0me1oo/YZ-Agent/internal/model"
)

type contextualKernel struct {
	Kernel
	started chan struct{}
}

func (k *contextualKernel) StartContext(ctx context.Context, _ *model.NodeSpec, _ []model.UserSpec, _ TLSCert) error {
	close(k.started)
	<-ctx.Done()
	return ctx.Err()
}

func (k *contextualKernel) ReloadContext(ctx context.Context, _ *model.NodeSpec, _ []model.UserSpec, _ TLSCert) error {
	close(k.started)
	<-ctx.Done()
	return ctx.Err()
}

func TestLifecycleContextCancelsPreparation(t *testing.T) {
	for _, test := range []struct {
		name string
		call func(context.Context, Kernel, *model.NodeSpec, []model.UserSpec, TLSCert) error
	}{
		{name: "start", call: StartContext},
		{name: "reload", call: ReloadContext},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			result := make(chan error, 1)
			k := &contextualKernel{started: make(chan struct{})}
			go func() { result <- test.call(ctx, k, &model.NodeSpec{}, nil, TLSCert{}) }()
			<-k.started
			cancel()
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Fatalf("lifecycle preparation did not cancel: %v", err)
			}
		})
	}
}
