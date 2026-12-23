import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import java.io.BufferedReader;
import java.io.IOException;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.io.UncheckedIOException;
import java.lang.reflect.InvocationTargetException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.CompletionException;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.stream.Stream;
import software.amazon.awssdk.core.SdkRequest;
import software.amazon.awssdk.core.async.AsyncRequestBody;
import software.amazon.awssdk.core.sync.RequestBody;
import software.amazon.awssdk.core.util.VersionInfo;
import software.amazon.awssdk.regions.Region;
import software.amazon.awssdk.services.s3.S3AsyncClient;
import software.amazon.awssdk.services.s3.S3Client;
import software.amazon.awssdk.services.s3.model.*;
import software.amazon.awssdk.services.s3.presigner.S3Presigner;
import software.amazon.awssdk.transfer.s3.S3TransferManager;

/** The story's operations with the AWS SDK for Java v2: "sync" and "async" differ only in how a call is made. */
public class Adapter {
    static final ObjectMapper JSON = new ObjectMapper();
    static final Region REGION = Region.of(System.getenv("AWS_REGION"));
    static boolean async;
    static Class<?> type;
    static Object client;

    interface Operation {
        Object run(JsonNode values) throws Exception;
    }

    public static void main(String[] arguments) throws Exception {
        async = arguments[0].equals("async");
        type = async ? S3AsyncClient.class : S3Client.class;
        client = async ? S3AsyncClient.create() : S3Client.create();
        Map<String, Operation> operations = operations();
        BufferedReader input = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8));
        for (String line = input.readLine(); line != null; line = input.readLine()) {
            JsonNode values = JSON.readTree(line);
            ObjectNode answer = JSON.createObjectNode();
            try {
                Object got = operations.get(values.get("op").asText()).run(values);
                answer.set("ok", JSON.valueToTree(got instanceof Map ? got : Map.of()));
            } catch (Throwable problem) {
                while (problem.getCause() != null && !(problem instanceof S3Exception)
                        && (problem instanceof CompletionException || problem instanceof InvocationTargetException)) {
                    problem = problem.getCause();
                }
                ObjectNode error = answer.putObject("error").put("message", problem.toString());
                if (problem instanceof S3Exception refusal) {
                    error.put("status", refusal.statusCode());
                    error.put("code", refusal.awsErrorDetails() == null ? null : refusal.awsErrorDetails().errorCode());
                }
            }
            System.out.write((JSON.writeValueAsString(answer) + "\n").getBytes(StandardCharsets.UTF_8));
            System.out.flush();
        }
        System.exit(0);
    }

    /** Both clients have the same methods. One answers directly, the other with a future. */
    @SuppressWarnings("unchecked")
    static <T> T call(String name, SdkRequest request, Object... body) throws Exception {
        Class<?>[] types = new Class<?>[1 + body.length];
        types[0] = request.getClass();
        Object[] values = new Object[1 + body.length];
        values[0] = request;
        for (int index = 0; index < body.length; index++) {
            types[index + 1] = body[index] instanceof Path ? Path.class : async ? AsyncRequestBody.class : RequestBody.class;
            values[index + 1] = body[index];
        }
        Object got = type.getMethod(name, types).invoke(client, values);
        return (T) (got instanceof CompletableFuture<?> future ? future.join() : got);
    }

    static Object contents(String file) throws IOException {
        byte[] bytes = Files.readAllBytes(Path.of(file));
        return async ? AsyncRequestBody.fromBytes(bytes) : RequestBody.fromBytes(bytes);
    }

    static InputStream stream(String file) {
        try {
            return new ProcessBuilder("cat", file).start().getInputStream();
        } catch (IOException problem) {
            throw new UncheckedIOException(problem);
        }
    }

    static String text(JsonNode values, String name) {
        return values.hasNonNull(name) ? values.get(name).asText() : null;
    }

    static Map<String, String> pairs(JsonNode node) {
        Map<String, String> pairs = new LinkedHashMap<>();
        if (node != null) {
            node.fields().forEachRemaining(one -> pairs.put(one.getKey(), one.getValue().asText()));
        }
        return pairs;
    }

    static List<String> texts(JsonNode node) {
        List<String> texts = new ArrayList<>();
        node.forEach(one -> texts.add(one.asText()));
        return texts;
    }

    /** Map.of refuses null, and S3 leaves many values out. */
    static Map<String, Object> told(Object... namesAndValues) {
        Map<String, Object> told = new HashMap<>();
        for (int index = 0; index < namesAndValues.length; index += 2) {
            told.put((String) namesAndValues[index], namesAndValues[index + 1]);
        }
        return told;
    }

    static PutObjectRequest putRequest(JsonNode v) {
        return PutObjectRequest.builder().bucket(text(v, "bucket")).key(text(v, "key"))
                .contentType(text(v, "content_type")).cacheControl(text(v, "cache_control"))
                .contentDisposition(text(v, "content_disposition")).contentLanguage(text(v, "content_language"))
                .metadata(pairs(v.get("metadata"))).ifNoneMatch(text(v, "if_none_match"))
                .checksumSHA256(text(v, "checksum_sha256")).build();
    }

    static Object put(JsonNode v, Object body) throws Exception {
        PutObjectResponse got = call("putObject", putRequest(v), body);
        return told("etag", got.eTag(), "version_id", got.versionId());
    }

    static Map<String, Operation> operations() {
        Map<String, Operation> all = new HashMap<>();
        all.put("version", v -> told("version", "software.amazon.awssdk:s3 " + VersionInfo.SDK_VERSION));

        all.put("create_bucket", v -> {
            CreateBucketRequest.Builder request = CreateBucketRequest.builder().bucket(text(v, "bucket"));
            if (!REGION.equals(Region.US_EAST_1)) {
                request.createBucketConfiguration(where -> where.locationConstraint(REGION.id()));
            }
            return call("createBucket", request.build());
        });
        all.put("head_bucket", v -> call("headBucket", HeadBucketRequest.builder().bucket(text(v, "bucket")).build()));
        all.put("list_buckets", v -> {
            ListBucketsResponse got = call("listBuckets", ListBucketsRequest.builder().build());
            return told("buckets", got.buckets().stream().map(Bucket::name).toList());
        });
        all.put("bucket_location", v -> {
            GetBucketLocationResponse got = call("getBucketLocation",
                    GetBucketLocationRequest.builder().bucket(text(v, "bucket")).build());
            return told("region", got.locationConstraintAsString());
        });
        all.put("delete_bucket", v -> call("deleteBucket", DeleteBucketRequest.builder().bucket(text(v, "bucket")).build()));

        all.put("put", v -> put(v, contents(text(v, "file"))));
        all.put("put_file", v -> put(v, Path.of(text(v, "file"))));
        all.put("put_stream", v -> {
            String file = text(v, "file");
            if (!async) {
                return put(v, RequestBody.fromContentProvider(() -> stream(file), "application/octet-stream"));
            }
            // Without a length the async client asks for this setting.
            try (S3AsyncClient parts = S3AsyncClient.builder().multipartEnabled(true).build()) {
                parts.putObject(putRequest(v), AsyncRequestBody.fromInputStream(stream(file), null, Executors.newSingleThreadExecutor())).join();
            }
            return null;
        });
        all.put("put_many", v -> {
            var pool = Executors.newFixedThreadPool(8);
            try (Stream<Path> files = Files.list(Path.of(text(v, "folder")))) {
                List<Future<?>> work = new ArrayList<>();
                files.forEach(file -> work.add(pool.submit(() -> call("putObject", PutObjectRequest.builder()
                        .bucket(text(v, "bucket")).key(text(v, "prefix") + file.getFileName()).build(), contents(file.toString())))));
                for (Future<?> one : work) {
                    one.get();
                }
            } finally {
                pool.shutdown();
            }
            return null;
        });
        all.put("get", v -> {
            Files.deleteIfExists(Path.of(text(v, "file")));
            return call("getObject", GetObjectRequest.builder().bucket(text(v, "bucket")).key(text(v, "key"))
                    .range(text(v, "range")).ifMatch(text(v, "if_match")).ifNoneMatch(text(v, "if_none_match"))
                    .versionId(text(v, "version_id")).build(), Path.of(text(v, "file")));
        });
        all.put("head", v -> {
            HeadObjectResponse got = call("headObject",
                    HeadObjectRequest.builder().bucket(text(v, "bucket")).key(text(v, "key")).build());
            return told("size", got.contentLength(), "etag", got.eTag(), "last_modified", got.lastModified().toString(),
                    "content_type", got.contentType(), "cache_control", got.cacheControl(), "metadata", got.metadata(),
                    "content_disposition", got.contentDisposition(), "content_language", got.contentLanguage());
        });
        all.put("list", v -> {
            List<String> keys = new ArrayList<>(), prefixes = new ArrayList<>();
            String token = null;
            do {
                ListObjectsV2Response page = call("listObjectsV2", ListObjectsV2Request.builder().bucket(text(v, "bucket"))
                        .prefix(text(v, "prefix")).delimiter(text(v, "delimiter")).continuationToken(token)
                        .maxKeys(v.hasNonNull("page_size") ? v.get("page_size").asInt() : null).build());
                page.contents().forEach(one -> keys.add(one.key()));
                page.commonPrefixes().forEach(one -> prefixes.add(one.prefix()));
                token = page.isTruncated() ? page.nextContinuationToken() : null;
            } while (token != null);
            return told("keys", keys, "prefixes", prefixes);
        });

        all.put("copy", v -> {
            CopyObjectRequest.Builder request = CopyObjectRequest.builder().sourceBucket(text(v, "bucket"))
                    .sourceKey(text(v, "source_key")).destinationBucket(text(v, "bucket")).destinationKey(text(v, "key"));
            if (v.has("replace")) {
                request.metadataDirective(MetadataDirective.REPLACE).contentType(text(v.get("replace"), "content_type"))
                        .metadata(pairs(v.get("replace").get("metadata")));
            }
            return call("copyObject", request.build());
        });
        all.put("delete", v -> {
            DeleteObjectResponse got = call("deleteObject", DeleteObjectRequest.builder().bucket(text(v, "bucket"))
                    .key(text(v, "key")).versionId(text(v, "version_id")).build());
            return told("delete_marker", got.deleteMarker(), "version_id", got.versionId());
        });
        all.put("delete_many", v -> {
            List<ObjectIdentifier> keys = texts(v.get("keys")).stream().map(key -> ObjectIdentifier.builder().key(key).build()).toList();
            DeleteObjectsResponse got = call("deleteObjects",
                    DeleteObjectsRequest.builder().bucket(text(v, "bucket")).delete(one -> one.objects(keys)).build());
            return told("deleted", got.deleted().stream().map(DeletedObject::key).toList());
        });

        all.put("create_upload", v -> {
            CreateMultipartUploadResponse got = call("createMultipartUpload", CreateMultipartUploadRequest.builder()
                    .bucket(text(v, "bucket")).key(text(v, "key")).contentType(text(v, "content_type"))
                    .metadata(pairs(v.get("metadata"))).build());
            return told("upload_id", got.uploadId());
        });
        all.put("upload_part", v -> {
            UploadPartResponse got = call("uploadPart", UploadPartRequest.builder().bucket(text(v, "bucket")).key(text(v, "key"))
                    .uploadId(text(v, "upload_id")).partNumber(v.get("part").asInt()).build(), contents(text(v, "file")));
            return told("etag", got.eTag());
        });
        all.put("list_parts", v -> {
            ListPartsResponse got = call("listParts", ListPartsRequest.builder().bucket(text(v, "bucket")).key(text(v, "key"))
                    .uploadId(text(v, "upload_id")).build());
            return told("parts", got.parts().stream()
                    .map(one -> told("part", one.partNumber(), "etag", one.eTag(), "size", one.size())).toList());
        });
        all.put("complete_upload", v -> {
            List<CompletedPart> parts = new ArrayList<>();
            v.get("parts").forEach(one -> parts.add(CompletedPart.builder().partNumber(one.get("part").asInt()).eTag(text(one, "etag")).build()));
            CompleteMultipartUploadResponse got = call("completeMultipartUpload", CompleteMultipartUploadRequest.builder()
                    .bucket(text(v, "bucket")).key(text(v, "key")).uploadId(text(v, "upload_id")).multipartUpload(one -> one.parts(parts)).build());
            return told("etag", got.eTag());
        });
        all.put("abort_upload", v -> call("abortMultipartUpload", AbortMultipartUploadRequest.builder()
                .bucket(text(v, "bucket")).key(text(v, "key")).uploadId(text(v, "upload_id")).build()));
        all.put("list_uploads", v -> {
            ListMultipartUploadsResponse got = call("listMultipartUploads",
                    ListMultipartUploadsRequest.builder().bucket(text(v, "bucket")).build());
            return told("uploads", got.uploads().stream().map(one -> told("key", one.key(), "upload_id", one.uploadId())).toList());
        });

        all.put("presign", v -> {
            Duration expires = Duration.ofSeconds(v.get("expires").asInt());
            try (S3Presigner presigner = S3Presigner.create()) {
                return told("url", (text(v, "method").equals("PUT")
                        ? presigner.presignPutObject(one -> one.signatureDuration(expires).putObjectRequest(putRequest(v)))
                        : presigner.presignGetObject(one -> one.signatureDuration(expires)
                                .getObjectRequest(get -> get.bucket(text(v, "bucket")).key(text(v, "key"))))).url().toString());
            }
        });
        all.put("enable_versioning", v -> call("putBucketVersioning", PutBucketVersioningRequest.builder().bucket(text(v, "bucket"))
                .versioningConfiguration(one -> one.status(BucketVersioningStatus.ENABLED)).build()));
        all.put("list_versions", v -> {
            ListObjectVersionsResponse got = call("listObjectVersions",
                    ListObjectVersionsRequest.builder().bucket(text(v, "bucket")).build());
            return told("versions", got.versions().stream()
                            .map(one -> told("key", one.key(), "version_id", one.versionId(), "latest", one.isLatest())).toList(),
                    "markers", got.deleteMarkers().stream()
                            .map(one -> told("key", one.key(), "version_id", one.versionId(), "latest", one.isLatest())).toList());
        });
        all.put("put_tags", v -> {
            List<Tag> tags = pairs(v.get("tags")).entrySet().stream()
                    .map(one -> Tag.builder().key(one.getKey()).value(one.getValue()).build()).toList();
            return call("putObjectTagging", PutObjectTaggingRequest.builder().bucket(text(v, "bucket")).key(text(v, "key"))
                    .tagging(one -> one.tagSet(tags)).build());
        });
        all.put("get_tags", v -> {
            GetObjectTaggingResponse got = call("getObjectTagging",
                    GetObjectTaggingRequest.builder().bucket(text(v, "bucket")).key(text(v, "key")).build());
            Map<String, String> tags = new HashMap<>();
            got.tagSet().forEach(one -> tags.put(one.key(), one.value()));
            return told("tags", tags);
        });

        // The transfer manager works only with the async client.
        all.put("helper_upload", v -> transfer(manager -> manager.uploadFile(one -> one.source(Path.of(text(v, "file")))
                .putObjectRequest(putRequest(v))).completionFuture()));
        all.put("helper_download", v -> transfer(manager -> manager.downloadFile(one -> one.destination(Path.of(text(v, "file")))
                .getObjectRequest(get -> get.bucket(text(v, "bucket")).key(text(v, "key")))).completionFuture()));
        all.put("helper_copy", v -> transfer(manager -> manager.copy(one -> one.copyObjectRequest(copy -> copy
                .sourceBucket(text(v, "bucket")).sourceKey(text(v, "source_key"))
                .destinationBucket(text(v, "bucket")).destinationKey(text(v, "key")))).completionFuture()));
        return all;
    }

    static Object transfer(java.util.function.Function<S3TransferManager, CompletableFuture<?>> work) {
        try (S3TransferManager manager = S3TransferManager.create()) {
            work.apply(manager).join();
        }
        return null;
    }
}
