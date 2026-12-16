package pulsegce

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type computeTokenFunc func() (*oauth2.Token, error)

func (source computeTokenFunc) Token() (*oauth2.Token, error) { return source() }

type computeRoundTripFunc func(*http.Request) (*http.Response, error)

func (transport computeRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestCloudCanceledTokenRetrievalCannotSendCreate(test *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	calls := make(chan struct{}, 1)
	client := &http.Client{Transport: &oauth2.Transport{
		Source: computeTokenFunc(func() (*oauth2.Token, error) {
			close(entered)
			<-release
			return &oauth2.Token{AccessToken: "offline-fixture-token"}, nil
		}),
		Base: computeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			calls <- struct{}{}
			_ = request.Body.Close()
			return nil, errors.New("canceled create reached HTTP transport")
		}),
	}}
	compute, err := NewLoopbackCompute(client, "http://127.0.0.1")
	if err != nil {
		test.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := compute.insert(ctx, cloudTestScope, "offline-fixture", map[string]any{"name": "pulse-offline"})
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		test.Fatal("request did not reach token retrieval")
	}
	cancel()
	unblock()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) || len(calls) != 0 {
			test.Fatalf("late token allowed a create: sends=%d, error=%v", len(calls), err)
		}
	case <-time.After(time.Second):
		test.Fatal("request did not exit after token retrieval")
	}
}
