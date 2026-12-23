<?php

use Aws\Exception\AwsException;
use Aws\S3\MultipartCopy;
use Aws\S3\MultipartUploader;
use Aws\S3\S3Client;
use Aws\S3\S3Transfer\Models\DownloadFileRequest;
use Aws\S3\S3Transfer\Models\DownloadRequest;
use Aws\S3\S3Transfer\Models\UploadRequest;
use Aws\S3\S3Transfer\S3TransferManager;

require __DIR__ . '/vendor/autoload.php';

const NAMES = [
    'bucket' => 'Bucket', 'key' => 'Key', 'content_type' => 'ContentType', 'cache_control' => 'CacheControl',
    'content_disposition' => 'ContentDisposition', 'content_language' => 'ContentLanguage', 'metadata' => 'Metadata',
    'if_none_match' => 'IfNoneMatch', 'if_match' => 'IfMatch', 'range' => 'Range', 'version_id' => 'VersionId',
    'checksum_sha256' => 'ChecksumSHA256', 'upload_id' => 'UploadId', 'part' => 'PartNumber',
];

function named(array $values): array
{
    $known = [];
    foreach (array_intersect_key($values, NAMES) as $name => $value) {
        $known[NAMES[$name]] = $value;
    }
    return $known;
}

function versions(?array $list): array
{
    return array_map(fn ($one) => ['key' => $one['Key'], 'version_id' => $one['VersionId'], 'latest' => $one['IsLatest']], $list ?? []);
}

$s3 = new S3Client([]);

$put = function (array $v, $body) use ($s3) {
    $got = $s3->putObject(named($v) + ['Body' => $body]);
    return ['etag' => $got['ETag'], 'version_id' => $got['VersionId'] ?? null];
};

$operations = [
    'version' => fn () => ['version' => 'aws/aws-sdk-php ' . Aws\Sdk::VERSION],
    'create_bucket' => function ($v) use ($s3) {
        $region = $s3->getRegion();
        $elsewhere = $region === 'us-east-1' ? [] : ['CreateBucketConfiguration' => ['LocationConstraint' => $region]];
        $s3->createBucket(named($v) + $elsewhere);
    },
    'head_bucket' => function ($v) use ($s3) { $s3->headBucket(named($v)); },
    'list_buckets' => fn () => ['buckets' => array_column($s3->listBuckets()['Buckets'], 'Name')],
    'bucket_location' => fn ($v) => ['region' => $s3->getBucketLocation(named($v))['LocationConstraint'] ?? ''],
    'delete_bucket' => function ($v) use ($s3) { $s3->deleteBucket(named($v)); },
    'put' => fn ($v) => $put($v, file_get_contents($v['file'])),
    'put_file' => fn ($v) => $put($v, fopen($v['file'], 'rb')),
    // Not upload(): PHP says that a pipe is 0 bytes long, and upload() then sends it in one request and fails.
    'put_stream' => function ($v) use ($s3) {
        (new MultipartUploader($s3, popen('cat ' . escapeshellarg($v['file']), 'r'), ['bucket' => $v['bucket'], 'key' => $v['key']]))->upload();
    },
    'put_many' => function ($v) use ($s3) {
        $commands = function () use ($s3, $v) {
            foreach (array_diff(scandir($v['folder']), ['.', '..']) as $name) {
                yield $s3->getCommand('PutObject', [
                    'Bucket' => $v['bucket'], 'Key' => $v['prefix'] . $name, 'Body' => file_get_contents("{$v['folder']}/$name")]);
            }
        };
        foreach (Aws\CommandPool::batch($s3, $commands(), ['concurrency' => 8]) as $got) {
            if ($got instanceof Throwable) {
                throw $got;
            }
        }
    },
    // The SDK takes 304 for a success.
    'get' => fn ($v) => ['status' => $s3->getObject(named($v) + ['SaveAs' => $v['file']])['@metadata']['statusCode']],
    'head' => function ($v) use ($s3) {
        $got = $s3->headObject(named($v));
        $known = array_map(fn ($name) => $got[$name] ?? null, NAMES);
        return ['size' => $got['ContentLength'], 'etag' => $got['ETag'], 'last_modified' => (string) $got['LastModified']] + $known;
    },
    'list' => function ($v) use ($s3) {
        $input = named($v) + ['Prefix' => $v['prefix'] ?? '', 'Delimiter' => $v['delimiter'] ?? ''];
        $keys = $prefixes = [];
        foreach ($s3->getPaginator('ListObjectsV2', $input + (isset($v['page_size']) ? ['MaxKeys' => $v['page_size']] : [])) as $page) {
            array_push($keys, ...array_column($page['Contents'] ?? [], 'Key'));
            array_push($prefixes, ...array_column($page['CommonPrefixes'] ?? [], 'Prefix'));
        }
        return ['keys' => $keys, 'prefixes' => $prefixes];
    },
    'copy' => function ($v) use ($s3) {
        $extra = isset($v['replace']) ? ['MetadataDirective' => 'REPLACE'] + named($v['replace']) : [];
        $s3->copyObject(named($v) + ['CopySource' => $v['bucket'] . '/' . rawurlencode($v['source_key'])] + $extra);
    },
    'delete' => function ($v) use ($s3) {
        $got = $s3->deleteObject(named($v));
        return ['delete_marker' => $got['DeleteMarker'] ?? null, 'version_id' => $got['VersionId'] ?? null];
    },
    'delete_many' => fn ($v) => ['deleted' => array_column($s3->deleteObjects(named($v) + [
        'Delete' => ['Objects' => array_map(fn ($key) => ['Key' => $key], $v['keys'])]])['Deleted'] ?? [], 'Key')],
    'create_upload' => fn ($v) => ['upload_id' => $s3->createMultipartUpload(named($v))['UploadId']],
    'upload_part' => fn ($v) => ['etag' => $s3->uploadPart(named($v) + ['Body' => file_get_contents($v['file'])])['ETag']],
    'list_parts' => fn ($v) => ['parts' => array_map(
        fn ($one) => ['part' => $one['PartNumber'], 'etag' => $one['ETag'], 'size' => (int) $one['Size']], $s3->listParts(named($v))['Parts'])],
    'complete_upload' => fn ($v) => ['etag' => $s3->completeMultipartUpload(named($v) + ['MultipartUpload' => ['Parts' => array_map(
        fn ($one) => ['PartNumber' => $one['part'], 'ETag' => $one['etag']], $v['parts'])]])['ETag']],
    'abort_upload' => function ($v) use ($s3) { $s3->abortMultipartUpload(named($v)); },
    'list_uploads' => fn ($v) => ['uploads' => array_map(
        fn ($one) => ['key' => $one['Key'], 'upload_id' => $one['UploadId']], $s3->listMultipartUploads(named($v))['Uploads'] ?? [])],
    'presign' => function ($v) use ($s3) {
        $command = $s3->getCommand($v['method'] === 'PUT' ? 'PutObject' : 'GetObject', named($v));
        return ['url' => (string) $s3->createPresignedRequest($command, "+{$v['expires']} seconds")->getUri()];
    },
    'enable_versioning' => function ($v) use ($s3) {
        $s3->putBucketVersioning(named($v) + ['VersioningConfiguration' => ['Status' => 'Enabled']]);
    },
    'list_versions' => function ($v) use ($s3) {
        $got = $s3->listObjectVersions(named($v));
        return ['versions' => versions($got['Versions']), 'markers' => versions($got['DeleteMarkers'])];
    },
    'put_tags' => function ($v) use ($s3) {
        $tags = array_map(fn ($name, $value) => ['Key' => $name, 'Value' => $value], array_keys($v['tags']), $v['tags']);
        $s3->putObjectTagging(named($v) + ['Tagging' => ['TagSet' => $tags]]);
    },
    'get_tags' => fn ($v) => ['tags' => array_column($s3->getObjectTagging(named($v))['TagSet'], 'Value', 'Key')],
    'helper_upload' => function ($v) use ($s3) {
        (new S3TransferManager($s3))->upload(new UploadRequest($v['file'], named($v)))->wait();
    },
    'helper_download' => function ($v) use ($s3) {
        (new S3TransferManager($s3))->downloadFile(new DownloadFileRequest($v['file'], false, new DownloadRequest(null, named($v))))->wait();
    },
    'helper_copy' => function ($v) use ($s3) {
        (new MultipartCopy($s3, "/{$v['bucket']}/{$v['source_key']}", ['bucket' => $v['bucket'], 'key' => $v['key']]))->copy();
    },
];

while (($line = fgets(STDIN)) !== false) {
    $values = json_decode($line, true);
    try {
        $got = $operations[$values['op']]($values) ?? [];
        $answer = ($got['status'] ?? 200) === 304 ? ['error' => ['status' => 304]] : ['ok' => (object) $got];
    } catch (Throwable $problem) {
        $lines = array_map(fn ($one) => basename($one['file'] ?? '') . ':' . ($one['line'] ?? ''), array_slice($problem->getTrace(), 0, 6));
        $answer = ['error' => ['message' => get_class($problem) . ': ' . $problem->getMessage() . ' at ' . implode(', ', $lines)]];
        if ($problem instanceof AwsException) {
            $answer['error'] += ['code' => $problem->getAwsErrorCode(), 'status' => $problem->getStatusCode()];
        }
    }
    echo json_encode($answer, JSON_THROW_ON_ERROR), "\n";
}
