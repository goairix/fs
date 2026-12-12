package s3

import (
	"context"
	"sort"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/goairix/fs/v2"
)

func toS3StorageClass(sc fs.StorageClass) types.StorageClass {
	switch sc {
	case fs.StorageStandard:
		return types.StorageClassStandard
	case fs.StorageInfrequentAccess:
		return types.StorageClassStandardIa
	case fs.StorageArchive:
		return types.StorageClassGlacier
	case fs.StorageColdArchive:
		return types.StorageClassDeepArchive
	default:
		return types.StorageClass(sc)
	}
}

func fromS3StorageClass(sc types.StorageClass) fs.StorageClass {
	switch sc {
	case "":
		return ""
	case types.StorageClassStandard:
		return fs.StorageStandard
	case types.StorageClassStandardIa:
		return fs.StorageInfrequentAccess
	case types.StorageClassGlacier:
		return fs.StorageArchive
	case types.StorageClassDeepArchive:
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

	out, err := d.client.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, mapError("get_tags", p, err)
	}
	tags := make(fs.Tags)
	if out != nil {
		for _, tag := range out.TagSet {
			if k := aws.ToString(tag.Key); k != "" {
				tags[k] = aws.ToString(tag.Value)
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
	tagSet := make([]types.Tag, 0, len(keys))
	for _, k := range keys {
		tagSet = append(tagSet, types.Tag{
			Key:   aws.String(k),
			Value: aws.String(validated[k]),
		})
	}

	var apiOpts []func(*s3.Options)
	if d.config.Endpoint != "" {
		apiOpts = append(apiOpts, s3.WithAPIOptions(withContentMD5Middleware))
	}
	_, err = d.client.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{
		Bucket:  aws.String(d.config.BucketName),
		Key:     aws.String(key),
		Tagging: &types.Tagging{TagSet: tagSet},
	}, apiOpts...)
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

	_, err = d.client.DeleteObjectTagging(ctx, &s3.DeleteObjectTaggingInput{
		Bucket: aws.String(d.config.BucketName),
		Key:    aws.String(key),
	})
	return mapError("delete_tags", p, err)
}
