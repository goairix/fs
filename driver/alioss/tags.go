package alioss

import (
	"context"
	"sort"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/goairix/fs/v2"
)

func toAliOSSStorageClass(sc fs.StorageClass) oss.StorageClassType {
	switch sc {
	case fs.StorageStandard:
		return oss.StorageClassStandard
	case fs.StorageInfrequentAccess:
		return oss.StorageClassIA
	case fs.StorageArchive:
		return oss.StorageClassArchive
	case fs.StorageColdArchive:
		return oss.StorageClassColdArchive
	default:
		return oss.StorageClassType(sc)
	}
}

func fromAliOSSStorageClass(sc string) fs.StorageClass {
	switch sc {
	case "":
		return ""
	case string(oss.StorageClassStandard):
		return fs.StorageStandard
	case string(oss.StorageClassIA):
		return fs.StorageInfrequentAccess
	case string(oss.StorageClassArchive):
		return fs.StorageArchive
	case string(oss.StorageClassColdArchive):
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

	out, err := d.client.GetObjectTagging(ctx, &oss.GetObjectTaggingRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(key),
	})
	if err != nil {
		return nil, mapError("get_tags", p, err)
	}
	tags := make(fs.Tags)
	if out != nil {
		for _, tag := range out.Tags {
			if k := oss.ToString(tag.Key); k != "" {
				tags[k] = oss.ToString(tag.Value)
			}
		}
	}
	return tags, nil
}

func (d *Driver) SetTags(ctx context.Context, p string, tags fs.Tags) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.checkOpen("set_tags", p); err != nil {
		return err
	}
	validated, err := fs.ValidateTags(tags)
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

	keys := make([]string, 0, len(validated))
	for k := range validated {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	ossTags := make([]oss.Tag, 0, len(keys))
	for _, k := range keys {
		ossTags = append(ossTags, oss.Tag{
			Key:   oss.Ptr(k),
			Value: oss.Ptr(validated[k]),
		})
	}

	_, err = d.client.PutObjectTagging(ctx, &oss.PutObjectTaggingRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(key),
		Tagging: &oss.Tagging{
			TagSet: &oss.TagSet{Tags: ossTags},
		},
	})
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

	_, err = d.client.DeleteObjectTagging(ctx, &oss.DeleteObjectTaggingRequest{
		Bucket: oss.Ptr(d.config.BucketName),
		Key:    oss.Ptr(key),
	})
	return mapError("delete_tags", p, err)
}
