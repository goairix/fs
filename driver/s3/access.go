package s3

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/goairix/fs"
)

func (driver *s3Fs) endpointURL() string {
	raw := strings.TrimRight(driver.config.Endpoint, "/")
	if raw == "" {
		if driver.config.Region != "" {
			raw = fmt.Sprintf("s3.%s.amazonaws.com", driver.config.Region)
		} else {
			raw = "s3.amazonaws.com"
		}
	}
	scheme := "https"
	host := raw
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			host = u.Host
			if u.Scheme != "" {
				scheme = u.Scheme
			}
		}
	}
	if driver.config.UsePathStyle {
		return fmt.Sprintf("%s://%s/%s", scheme, host, driver.config.BucketName)
	}
	return fmt.Sprintf("%s://%s.%s", scheme, driver.config.BucketName, host)
}

func (driver *s3Fs) SignFullUrl(ctx context.Context, path string, opts ...fs.Option) (string, error) {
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

	presignClient := s3.NewPresignClient(driver.client)
	signResult, err := presignClient.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(driver.config.BucketName),
		Key:    aws.String(path),
	}, func(opts *s3.PresignOptions) {
		opts.Expires = expires
	})
	if err != nil {
		return "", err
	}

	signUrl := strings.Replace(signResult.URL, "http://", "https://", 1)
	if useCdnDomain {
		httpsEndpoint := strings.Replace(endpoint, "http://", "https://", 1)
		signUrl = strings.Replace(signUrl, httpsEndpoint, cdnDomain, 1)
	}

	return signUrl, nil
}

func (driver *s3Fs) FullUrl(ctx context.Context, path string, opts ...fs.Option) (string, error) {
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

		presignClient := s3.NewPresignClient(driver.client)
		signResult, err := presignClient.PresignGetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(driver.config.BucketName),
			Key:    aws.String(path),
		}, func(opts *s3.PresignOptions) {
			opts.Expires = expires
		})
		if err != nil {
			return "", err
		}

		fullUrl = strings.Replace(signResult.URL, "http://", "https://", 1)
		if useCdnDomain {
			httpsEndpoint := strings.Replace(endpoint, "http://", "https://", 1)
			fullUrl = strings.Replace(fullUrl, httpsEndpoint, cdnDomain, 1)
		}
	} else {
		fullUrl = fmt.Sprintf("%s/%s", cdnDomain, path)
	}

	return fullUrl, nil
}

func (driver *s3Fs) RelativePath(ctx context.Context, fullUrl string, opts ...fs.Option) (string, error) {
	u, err := url.Parse(fullUrl)
	if err != nil {
		return "", err
	}

	originalPath := strings.TrimPrefix(u.Path, "/")
	if driver.config.UsePathStyle && driver.config.BucketName != "" {
		if originalPath == driver.config.BucketName {
			return "", nil
		}
		originalPath = strings.TrimPrefix(originalPath, driver.config.BucketName+"/")
	}
	return originalPath, nil
}
