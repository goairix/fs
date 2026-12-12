package txcos

import (
	"context"
	"sort"

	"github.com/goairix/fs/v2"
	"github.com/tencentyun/cos-go-sdk-v5"
)

func toTXCOSStorageClass(sc fs.StorageClass) string {
	switch sc {
	case "":
		return ""
	case fs.StorageStandard:
		return "STANDARD"
	case fs.StorageInfrequentAccess:
		return "STANDARD_IA"
	case fs.StorageArchive:
		return "ARCHIVE"
	case fs.StorageColdArchive:
		return "DEEP_ARCHIVE"
	default:
		return string(sc)
	}
}

func fromTXCOSStorageClass(sc string) fs.StorageClass {
	switch sc {
	case "":
		return ""
	case "STANDARD":
		return fs.StorageStandard
	case "STANDARD_IA":
		return fs.StorageInfrequentAccess
	case "ARCHIVE":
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

	res, resp, err := d.client.Object.GetTagging(ctx, key)
	closeResponse(resp)
	if err != nil {
		return nil, mapError("get_tags", p, err)
	}
	tags := make(fs.Tags)
	if res != nil {
		for _, tag := range res.TagSet {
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
	tagSet := make([]cos.ObjectTaggingTag, 0, len(keys))
	for _, k := range keys {
		tagSet = append(tagSet, cos.ObjectTaggingTag{
			Key:   k,
			Value: validated[k],
		})
	}

	resp, err := d.client.Object.PutTagging(ctx, key, &cos.ObjectPutTaggingOptions{
		TagSet: tagSet,
	})
	closeResponse(resp)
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

	resp, err := d.client.Object.DeleteTagging(ctx, key)
	closeResponse(resp)
	return mapError("delete_tags", p, err)
}
