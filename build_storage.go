package pulsegce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google/downscope"
)

const storageHost = "https://storage.googleapis.com"

var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

type buildObject struct {
	Name, Generation, Digest string
}

func (builder *NativeBuilder) stageObject(ctx context.Context, name string, asset artifact) (buildObject, error) {
	file, err := os.Open(asset.path)
	if err != nil {
		return buildObject{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return buildObject{}, err
	}
	query := url.Values{"uploadType": {"media"}, "name": {name}, "ifGenerationMatch": {"0"}}
	target := storageHost + "/upload/storage/v1/b/" + builder.config.BuildBucket + "/o?" + query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, file)
	if err != nil {
		return buildObject{}, err
	}
	request.ContentLength = info.Size()
	request.Header.Set("Content-Type", "application/octet-stream")
	response, err := builder.compute.client.Do(request)
	if err != nil {
		return buildObject{}, errors.New("build input upload unconfirmed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return buildObject{}, fmt.Errorf("build input upload returned HTTP %d", response.StatusCode)
	}
	var result struct{ Bucket, Name, Generation string }
	if json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&result) != nil || result.Bucket != builder.config.BuildBucket || result.Name != name || !numericID.MatchString(result.Generation) {
		return buildObject{}, errors.New("build input upload identity unconfirmed")
	}
	return buildObject{name, result.Generation, asset.digest}, nil
}

func (builder *NativeBuilder) removeObjects(ctx context.Context, objects ...buildObject) error {
	var failures error
	for _, object := range objects {
		if object.Generation == "" {
			continue
		}
		query := url.Values{"generation": {object.Generation}, "ifGenerationMatch": {object.Generation}}
		target := storageHost + "/storage/v1/b/" + builder.config.BuildBucket + "/o/" + url.PathEscape(object.Name) + "?" + query.Encode()
		err := builder.compute.request(ctx, http.MethodDelete, target, nil, nil)
		if err != nil && !errors.Is(err, ErrResourceNotFound) {
			failures = errors.Join(failures, fmt.Errorf("clean build input %s generation %s: %w", object.Name, object.Generation, err))
		}
	}
	return failures
}

func (builder *NativeBuilder) bakeToken(ctx context.Context, objects ...buildObject) (*oauth2.Token, error) {
	transport, ok := builder.compute.client.Transport.(*oauth2.Transport)
	if !ok || len(objects) != 2 {
		return nil, errors.New("cannot downscope preparation ADC")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Transport: transport.Base, CheckRedirect: builder.compute.client.CheckRedirect})
	conditions := make([]string, 0, len(objects))
	for _, object := range objects {
		conditions = append(conditions, fmt.Sprintf("resource.name == 'projects/_/buckets/%s/objects/%s'", builder.config.BuildBucket, object.Name))
	}
	source, err := downscope.NewTokenSource(ctx, downscope.DownscopingConfig{RootSource: transport.Source, Rules: []downscope.AccessBoundaryRule{{
		AvailableResource:    "//storage.googleapis.com/projects/_/buckets/" + builder.config.BuildBucket,
		AvailablePermissions: []string{"inRole:roles/storage.objectViewer"},
		Condition:            &downscope.AvailabilityCondition{Expression: strings.Join(conditions, " || ")},
	}}})
	if err != nil {
		return nil, errors.New("cannot configure build credential exchange")
	}
	token, err := source.Token()
	if err != nil || token == nil || !token.Valid() || token.Expiry.IsZero() || time.Until(token.Expiry) > time.Hour+time.Minute || len(token.AccessToken) > 8192 {
		return nil, errors.New("scoped build credential exchange failed")
	}
	return token, nil
}
