package minio

import (
	"context"
	"fmt"

	"github.com/goairix/fs/v2"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/tags"
)

func toMinIOStorageClass(sc fs.StorageClass) string {
	switch sc {
	case "":
		return ""
	case fs.StorageStandard:
		return "STANDARD"
	case fs.StorageInfrequentAccess:
		return "STANDARD_IA"
	case fs.StorageArchive:
		return "GLACIER"
	case fs.StorageColdArchive:
		return "DEEP_ARCHIVE"
	default:
		return string(sc)
	}
}

func fromMinIOStorageClass(sc string) fs.StorageClass {
	switch sc {
	case "":
		return ""
	case "STANDARD":
		return fs.StorageStandard
	case "STANDARD_IA":
		return fs.StorageInfrequentAccess
	case "GLACIER":
		return fs.StorageArchive
	case "DEEP_ARCHIVE":
		return fs.StorageColdArchive
	default:
		return fs.StorageClass(sc)
	}
}

func (d *Driver) GetTags(ctx context.Context, p string) (fs.Tags, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.checkOpen("get_tags", p); err != nil {
		return nil, err
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return nil, fs.WrapPathError("get_tags", p, err)
	}
	logical, _ := d.scope.FromBackend(key)
	if logical == "" {
		return nil, fs.WrapPathError("get_tags", p, fs.ErrIsDir)
	}

	out, err := d.client.GetObjectTagging(ctx, d.config.BucketName, key, minio.GetObjectTaggingOptions{})
	if err != nil {
		return nil, mapError("get_tags", p, err)
	}
	res := make(fs.Tags)
	if out != nil {
		for k, v := range out.ToMap() {
			res[k] = v
		}
	}
	return res, nil
}

func (d *Driver) SetTags(ctx context.Context, p string, objTags fs.Tags) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("set_tags", p); err != nil {
		return err
	}
	validated, err := fs.ValidateTags(objTags)
	if err != nil {
		return fs.WrapPathError("set_tags", p, err)
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("set_tags", p, err)
	}
	logical, _ := d.scope.FromBackend(key)
	if logical == "" {
		return fs.WrapPathError("set_tags", p, fs.ErrIsDir)
	}
	if len(validated) == 0 {
		return d.DeleteTags(ctx, p)
	}

	t, err := tags.NewTags(map[string]string(validated), true)
	if err != nil {
		return fs.WrapPathError("set_tags", p, fmt.Errorf("%v: %w", err, fs.ErrInvalidArgument))
	}
	err = d.client.PutObjectTagging(ctx, d.config.BucketName, key, t, minio.PutObjectTaggingOptions{})
	return mapError("set_tags", p, err)
}

func (d *Driver) DeleteTags(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("delete_tags", p); err != nil {
		return err
	}
	key, err := d.scope.ToBackend(p)
	if err != nil {
		return fs.WrapPathError("delete_tags", p, err)
	}
	logical, _ := d.scope.FromBackend(key)
	if logical == "" {
		return fs.WrapPathError("delete_tags", p, fs.ErrIsDir)
	}

	err = d.client.RemoveObjectTagging(ctx, d.config.BucketName, key, minio.RemoveObjectTaggingOptions{})
	return mapError("delete_tags", p, err)
}
