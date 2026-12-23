// The story's operations with the AWS SDK for .NET in its default configuration.
using System.Diagnostics;
using System.Text.Json;
using System.Text.Json.Nodes;
using Amazon.Runtime;
using Amazon.S3;
using Amazon.S3.Model;
using Amazon.S3.Transfer;

var s3 = new AmazonS3Client();
const string Meta = "x-amz-meta-";

string Text(JsonNode v, string name) => (string)v[name]!;
Dictionary<string, string> Pairs(JsonNode? node) =>
    node?.AsObject().ToDictionary(one => one.Key, one => (string)one.Value!) ?? [];

void SetHeaders(JsonNode v, HeadersCollection headers, MetadataCollection metadata)
{
    if (v["content_type"] is { } type) headers.ContentType = (string)type!;
    if (v["cache_control"] is { } cache) headers.CacheControl = (string)cache!;
    if (v["content_disposition"] is { } disposition) headers.ContentDisposition = (string)disposition!;
    if (v["content_language"] is { } language) headers["Content-Language"] = (string)language!;
    foreach (var (name, value) in Pairs(v["metadata"])) metadata.Add(name, value);
}

async Task<object?> Put(JsonNode v, Stream body)
{
    var request = new PutObjectRequest { BucketName = Text(v, "bucket"), Key = Text(v, "key"), InputStream = body };
    SetHeaders(v, request.Headers, request.Metadata);
    if (v["if_none_match"] is { } none) request.IfNoneMatch = (string)none!;
    if (v["checksum_sha256"] is { } checksum) request.ChecksumSHA256 = (string)checksum!;
    var got = await s3.PutObjectAsync(request);
    return new { etag = got.ETag, version_id = got.VersionId };
}

MemoryStream Contents(string file) => new(File.ReadAllBytes(file));

async Task<object?> Nothing(Task work)
{
    await work;
    return null;
}

var operations = new Dictionary<string, Func<JsonNode, Task<object?>>>
{
    ["version"] = _ => Task.FromResult<object?>(new
    {
        version = "AWSSDK.S3 " + FileVersionInfo.GetVersionInfo(typeof(AmazonS3Client).Assembly.Location).FileVersion,
    }),
    ["create_bucket"] = v => Nothing(s3.PutBucketAsync(new PutBucketRequest { BucketName = Text(v, "bucket"), UseClientRegion = true })),
    ["head_bucket"] = v => Nothing(s3.HeadBucketAsync(new HeadBucketRequest { BucketName = Text(v, "bucket") })),
    ["list_buckets"] = async _ => new { buckets = (await s3.ListBucketsAsync()).Buckets.Select(one => one.BucketName) },
    ["bucket_location"] = async v => new { region = (await s3.GetBucketLocationAsync(Text(v, "bucket"))).Location?.Value },
    ["delete_bucket"] = v => Nothing(s3.DeleteBucketAsync(Text(v, "bucket"))),

    ["put"] = v => Put(v, Contents(Text(v, "file"))),
    ["put_file"] = v => Put(v, File.OpenRead(Text(v, "file"))),
    ["put_stream"] = async v =>
    {
        using var cat = Process.Start(new ProcessStartInfo("cat", [Text(v, "file")]) { RedirectStandardOutput = true })!;
        await new TransferUtility(s3).UploadAsync(cat.StandardOutput.BaseStream, Text(v, "bucket"), Text(v, "key"));
        return null;
    },
    ["put_many"] = v => Nothing(Parallel.ForEachAsync(Directory.GetFiles(Text(v, "folder")),
        new ParallelOptions { MaxDegreeOfParallelism = 8 }, async (file, _) => await s3.PutObjectAsync(new PutObjectRequest
        {
            BucketName = Text(v, "bucket"), Key = Text(v, "prefix") + Path.GetFileName(file), InputStream = Contents(file),
        }))),
    ["get"] = async v =>
    {
        var request = new GetObjectRequest { BucketName = Text(v, "bucket"), Key = Text(v, "key") };
        if (v["range"] is { } range) request.ByteRange = new ByteRange((string)range!);
        if (v["if_match"] is { } match) request.EtagToMatch = (string)match!;
        if (v["if_none_match"] is { } none) request.EtagToNotMatch = (string)none!;
        if (v["version_id"] is { } version) request.VersionId = (string)version!;
        using var got = await s3.GetObjectAsync(request);
        await got.WriteResponseStreamToFileAsync(Text(v, "file"), false, CancellationToken.None);
        return null;
    },
    ["head"] = async v =>
    {
        var got = await s3.GetObjectMetadataAsync(Text(v, "bucket"), Text(v, "key"));
        return new
        {
            size = got.ContentLength, etag = got.ETag, last_modified = got.LastModified,
            content_type = got.Headers.ContentType, cache_control = got.Headers.CacheControl,
            content_disposition = got.Headers.ContentDisposition, content_language = got.Headers["Content-Language"],
            metadata = got.Metadata.Keys.ToDictionary(name => name.Replace(Meta, ""), name => got.Metadata[name]),
        };
    },
    ["list"] = async v =>
    {
        var request = new ListObjectsV2Request
        {
            BucketName = Text(v, "bucket"), Prefix = (string?)v["prefix"], Delimiter = (string?)v["delimiter"],
        };
        if (v["page_size"] is { } size) request.MaxKeys = (int)size;
        List<string> keys = [], prefixes = [];
        await foreach (var page in s3.Paginators.ListObjectsV2(request).Responses)
        {
            keys.AddRange((page.S3Objects ?? []).Select(one => one.Key));
            prefixes.AddRange(page.CommonPrefixes ?? []);
        }
        return new { keys, prefixes };
    },
    ["copy"] = v =>
    {
        var request = new CopyObjectRequest
        {
            SourceBucket = Text(v, "bucket"), SourceKey = Text(v, "source_key"),
            DestinationBucket = Text(v, "bucket"), DestinationKey = Text(v, "key"),
        };
        if (v["replace"] is { } replace)
        {
            request.MetadataDirective = S3MetadataDirective.REPLACE;
            SetHeaders(replace, request.Headers, request.Metadata);
        }
        return Nothing(s3.CopyObjectAsync(request));
    },
    ["delete"] = async v =>
    {
        var got = await s3.DeleteObjectAsync(new DeleteObjectRequest
        {
            BucketName = Text(v, "bucket"), Key = Text(v, "key"), VersionId = (string?)v["version_id"],
        });
        return new { delete_marker = got.DeleteMarker == "true", version_id = got.VersionId };
    },
    ["delete_many"] = async v =>
    {
        var got = await s3.DeleteObjectsAsync(new DeleteObjectsRequest
        {
            BucketName = Text(v, "bucket"), Objects = v["keys"]!.AsArray().Select(key => new KeyVersion { Key = (string)key! }).ToList(),
        });
        return new { deleted = got.DeletedObjects.Select(one => one.Key) };
    },

    ["create_upload"] = async v =>
    {
        var request = new InitiateMultipartUploadRequest { BucketName = Text(v, "bucket"), Key = Text(v, "key") };
        SetHeaders(v, request.Headers, request.Metadata);
        return new { upload_id = (await s3.InitiateMultipartUploadAsync(request)).UploadId };
    },
    ["upload_part"] = async v => new
    {
        etag = (await s3.UploadPartAsync(new UploadPartRequest
        {
            BucketName = Text(v, "bucket"), Key = Text(v, "key"), UploadId = Text(v, "upload_id"),
            PartNumber = (int)v["part"]!, InputStream = Contents(Text(v, "file")),
        })).ETag,
    },
    ["list_parts"] = async v => new
    {
        parts = (await s3.ListPartsAsync(Text(v, "bucket"), Text(v, "key"), Text(v, "upload_id"))).Parts
            .Select(one => new { part = one.PartNumber, etag = one.ETag, size = one.Size }),
    },
    ["complete_upload"] = async v => new
    {
        etag = (await s3.CompleteMultipartUploadAsync(new CompleteMultipartUploadRequest
        {
            BucketName = Text(v, "bucket"), Key = Text(v, "key"), UploadId = Text(v, "upload_id"),
            PartETags = v["parts"]!.AsArray().Select(one => new PartETag((int)one!["part"]!, Text(one, "etag"))).ToList(),
        })).ETag,
    },
    ["abort_upload"] = v => Nothing(s3.AbortMultipartUploadAsync(Text(v, "bucket"), Text(v, "key"), Text(v, "upload_id"))),
    ["list_uploads"] = async v => new
    {
        uploads = ((await s3.ListMultipartUploadsAsync(new ListMultipartUploadsRequest { BucketName = Text(v, "bucket") }))
            .MultipartUploads ?? []).Select(one => new { key = one.Key, upload_id = one.UploadId }),
    },

    ["presign"] = async v => new
    {
        // Without Protocol the address begins with https, also when the endpoint begins with http.
        url = await s3.GetPreSignedURLAsync(new GetPreSignedUrlRequest
        {
            Protocol = Protocol.HTTP,
            BucketName = Text(v, "bucket"), Key = Text(v, "key"), Verb = Text(v, "method") == "PUT" ? HttpVerb.PUT : HttpVerb.GET,
            Expires = DateTime.UtcNow.AddSeconds((int)v["expires"]!),
        }),
    },
    ["enable_versioning"] = v => Nothing(s3.PutBucketVersioningAsync(new PutBucketVersioningRequest
    {
        BucketName = Text(v, "bucket"), VersioningConfig = new S3BucketVersioningConfig { Status = VersionStatus.Enabled },
    })),
    ["list_versions"] = async v =>
    {
        var all = (await s3.ListVersionsAsync(Text(v, "bucket"))).Versions;
        object Told(bool marker) => all.Where(one => (one.IsDeleteMarker ?? false) == marker)
            .Select(one => new { key = one.Key, version_id = one.VersionId, latest = one.IsLatest });
        return new { versions = Told(false), markers = Told(true) };
    },
    ["put_tags"] = v => Nothing(s3.PutObjectTaggingAsync(new PutObjectTaggingRequest
    {
        BucketName = Text(v, "bucket"), Key = Text(v, "key"),
        Tagging = new Tagging { TagSet = Pairs(v["tags"]).Select(one => new Tag { Key = one.Key, Value = one.Value }).ToList() },
    })),
    ["get_tags"] = async v => new
    {
        tags = (await s3.GetObjectTaggingAsync(new GetObjectTaggingRequest { BucketName = Text(v, "bucket"), Key = Text(v, "key") }))
            .Tagging.ToDictionary(one => one.Key, one => one.Value),
    },

    ["helper_upload"] = v => Nothing(new TransferUtility(s3).UploadAsync(Text(v, "file"), Text(v, "bucket"), Text(v, "key"))),
    ["helper_download"] = v => Nothing(new TransferUtility(s3).DownloadAsync(Text(v, "file"), Text(v, "bucket"), Text(v, "key"))),
};

while (Console.ReadLine() is { } line)
{
    var values = JsonNode.Parse(line)!;
    object answer;
    try
    {
        answer = new { ok = await operations[Text(values, "op")](values) ?? new { } };
    }
    catch (AmazonServiceException problem) when (problem.StatusCode != 0)
    {
        answer = new { error = new { code = problem.ErrorCode, status = (int)problem.StatusCode, message = problem.Message } };
    }
    catch (Exception problem)
    {
        answer = new { error = new { message = $"{problem.GetType().Name}: {problem.Message}" } };
    }
    Console.WriteLine(JsonSerializer.Serialize(answer));
}
