package hwobs

import (
	"context"
	"sort"

	"github.com/goairix/fs/v2"
	"github.com/huaweicloud/huaweicloud-sdk-go-obs/obs"
)

func toHWOBSStorageClass(sc fs.StorageClass) obs.StorageClassType {
	switch sc {
	case fs.StorageStandard:
		return obs.StorageClassStandard
	case fs.StorageInfrequentAccess:
		return obs.StorageClassWarm
	case fs.StorageArchive:
		return obs.StorageClassCold
	case fs.StorageColdArchive:
		return obs.StorageClassDeepArchive
	default:
		return obs.StorageClassType(sc)
	}
}

func fromHWOBSStorageClass(sc obs.StorageClassType) fs.StorageClass {
	switch sc {
	case "":
		return ""
	case obs.StorageClassStandard:
		return fs.StorageStandard
	case obs.StorageClassWarm:
		return fs.StorageInfrequentAccess
	case obs.StorageClassCold:
		return fs.StorageArchive
	case obs.StorageClassDeepArchive:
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

	input := &obs.GetObjectTaggingInput{}
	input.Bucket = d.config.BucketName
	input.Key = key
	out, err := d.client.GetObjectTagging(input)
	if err != nil {
		return nil, mapError("get_tags", p, err)
	}
	tags := make(fs.Tags)
	if out != nil {
		for _, tag := range out.Tags {
			if tag.Key != "" {
				tags[tag.Key] = tag.Value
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
	obsTags := make([]obs.Tag, 0, len(keys))
	for _, k := range keys {
		obsTags = append(obsTags, obs.Tag{
			Key:   k,
			Value: validated[k],
		})
	}

	input := &obs.SetObjectTaggingInput{}
	input.Bucket = d.config.BucketName
	input.Key = key
	input.Tags = obsTags
	_, err = d.client.SetObjectTagging(input)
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

	input := &obs.DeleteObjectTaggingInput{}
	input.Bucket = d.config.BucketName
	input.Key = key
	_, err = d.client.DeleteObjectTagging(input)
	return mapError("delete_tags", p, err)
}
