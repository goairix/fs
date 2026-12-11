package alioss

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/goairix/fs"
)

func (driver *ossFs) endpointURL() string {
	host := strings.TrimRight(driver.config.Endpoint, "/")
	if strings.Contains(host, "://") {
		if u, err := url.Parse(host); err == nil && u.Host != "" {
			host = u.Host
		}
	}
	return fmt.Sprintf("https://%s.%s", driver.config.BucketName, host)
}

func (driver *ossFs) SignFullUrl(ctx context.Context, path string, opts ...fs.Option) (string, error) {
	path = driver.path(path)
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}

	endpoint := driver.endpointURL()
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

	signUrl, err := driver.bucket.SignURL(path, oss.HTTPGet, int64(expires.Seconds()), oss.WithContext(ctx))
	if err != nil {
		return "", err
	}

	signUrl = strings.Replace(signUrl, "http://", "https://", 1)

	if useCdnDomain {
		signUrl = strings.Replace(signUrl, endpoint, cdnDomain, 1)
	}

	return signUrl, nil
}

func (driver *ossFs) FullUrl(ctx context.Context, path string, opts ...fs.Option) (string, error) {
	path = driver.path(path)
	o := &fs.Options{}
	for _, opt := range opts {
		opt(o)
	}

	endpoint := driver.endpointURL()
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

		var err error
		fullUrl, err = driver.bucket.SignURL(path, oss.HTTPGet, int64(expires.Seconds()), oss.WithContext(ctx))
		if err != nil {
			return "", err
		}
		fullUrl = strings.Replace(fullUrl, "http://", "https://", 1)
		if useCdnDomain {
			fullUrl = strings.Replace(fullUrl, endpoint, cdnDomain, 1)
		}
	} else {
		fullUrl = fmt.Sprintf("%s/%s", cdnDomain, path)
	}

	return fullUrl, nil
}

func (driver *ossFs) RelativePath(ctx context.Context, fullUrl string, opts ...fs.Option) (string, error) {
	u, err := url.Parse(fullUrl)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(u.Path, "/"), nil
}
