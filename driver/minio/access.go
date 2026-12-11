package minio

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/goairix/fs"
)

func (driver *minioFs) endpointURL(scheme string) string {
	host := strings.TrimRight(driver.config.Endpoint, "/")
	if strings.Contains(host, "://") {
		if u, err := url.Parse(host); err == nil && u.Host != "" {
			host = u.Host
		}
	}
	return fmt.Sprintf("%s://%s/%s", scheme, host, driver.config.BucketName)
}

func (driver *minioFs) SignFullUrl(ctx context.Context, path string, opts ...fs.Option) (string, error) {
	path = driver.path(path)
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}

	endpoint := driver.endpointURL("https")
	cdnDomain := endpoint
	var useCdnDomain bool
	if o.CdnDomain != "" {
		cdnDomain = strings.TrimRight(o.CdnDomain, "/")
		useCdnDomain = true
	}

	expires := 2 * time.Hour
	if o.SignUrlExpires > 0 {
		expires = o.SignUrlExpires
	}

	signUrl, err := driver.client.PresignedGetObject(ctx, driver.config.BucketName, path, expires, nil)
	if err != nil {
		return "", err
	}

	fullUrl := strings.Replace(signUrl.String(), "http://", "https://", 1)
	if useCdnDomain {
		fullUrl = strings.Replace(fullUrl, endpoint, cdnDomain, 1)
	}

	return fullUrl, nil
}

func (driver *minioFs) FullUrl(ctx context.Context, path string, opts ...fs.Option) (string, error) {
	path = driver.path(path)
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}

	scheme := "http"
	if driver.config.UseSSL {
		scheme = "https"
	}
	endpoint := driver.endpointURL(scheme)
	cdnDomain := endpoint
	var useCdnDomain bool
	if o.CdnDomain != "" {
		cdnDomain = strings.TrimRight(o.CdnDomain, "/")
		useCdnDomain = true
	}

	var fullUrl string
	if driver.config.AccessMode == fs.Private {
		expires := 2 * time.Hour
		if o.SignUrlExpires > 0 {
			expires = o.SignUrlExpires
		}
		signUrl, err := driver.client.PresignedGetObject(ctx, driver.config.BucketName, path, expires, nil)
		if err != nil {
			return "", err
		}
		fullUrl = signUrl.String()
		if driver.config.UseSSL {
			fullUrl = strings.Replace(fullUrl, "http://", "https://", 1)
		}
		if useCdnDomain {
			fullUrl = strings.Replace(fullUrl, endpoint, cdnDomain, 1)
		}
	} else {
		fullUrl = fmt.Sprintf("%s/%s", cdnDomain, path)
	}

	return fullUrl, nil
}

func (driver *minioFs) RelativePath(ctx context.Context, fullUrl string, opts ...fs.Option) (string, error) {
	u, err := url.Parse(fullUrl)
	if err != nil {
		return "", err
	}

	originalPath := strings.TrimPrefix(u.Path, "/")
	if driver.config.BucketName != "" {
		if originalPath == driver.config.BucketName {
			return "", nil
		}
		originalPath = strings.TrimPrefix(originalPath, driver.config.BucketName+"/")
	}
	return originalPath, nil
}
