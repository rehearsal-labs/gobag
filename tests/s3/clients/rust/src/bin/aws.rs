//! The story's operations with the AWS SDK for Rust in its default configuration.
use adapter::{Answer, Refusal, Values, serve};
use aws_config::BehaviorVersion;
use aws_sdk_s3::Client;
use aws_sdk_s3::config::http::HttpResponse;
use aws_sdk_s3::error::{DisplayErrorContext, ProvideErrorMetadata, SdkError};
use aws_sdk_s3::presigning::PresigningConfig;
use aws_sdk_s3::primitives::ByteStream;
use aws_sdk_s3::types::{
    BucketLocationConstraint, BucketVersioningStatus, CompletedMultipartUpload, CompletedPart, CreateBucketConfiguration, Delete,
    MetadataDirective, ObjectIdentifier, Tag, Tagging, VersioningConfiguration,
};
use futures::{StreamExt, TryStreamExt, stream};
use serde_json::{Value, json};
use std::collections::HashMap;
use std::time::Duration;

fn refusal<E: ProvideErrorMetadata + std::error::Error + 'static>(error: SdkError<E, HttpResponse>) -> Refusal {
    Refusal {
        code: error.code().map(String::from),
        status: error.raw_response().map(|answer| answer.status().as_u16()),
        message: DisplayErrorContext(&error).to_string(),
    }
}

fn metadata(values: &Values) -> Option<HashMap<String, String>> {
    Some(values.pairs("metadata").into_iter().collect::<HashMap<_, _>>()).filter(|pairs| !pairs.is_empty())
}

async fn put(s3: &Client, v: &Values, body: ByteStream) -> Answer {
    let request = s3.put_object().bucket(v.text("bucket")).key(v.text("key")).body(body);
    let request = request.set_content_type(v.get("content_type")).set_cache_control(v.get("cache_control"));
    let request = request.set_content_disposition(v.get("content_disposition")).set_content_language(v.get("content_language"));
    let request = request.set_metadata(metadata(v)).set_if_none_match(v.get("if_none_match"));
    let got = request.set_checksum_sha256(v.get("checksum_sha256")).send().await.map_err(refusal)?;
    Ok(json!({ "etag": got.e_tag(), "version_id": got.version_id() }))
}

async fn play(s3: Client, operation: String, v: Values) -> Answer {
    let (bucket, key) = (v.text("bucket"), v.text("key"));
    match operation.as_str() {
        "version" => return Ok(json!({ "version": format!("aws-sdk-s3 {}", aws_sdk_s3::meta::PKG_VERSION) })),

        "create_bucket" => {
            let region = s3.config().region().unwrap().to_string();
            let elsewhere = (region != "us-east-1")
                .then(|| CreateBucketConfiguration::builder().location_constraint(BucketLocationConstraint::from(region.as_str())).build());
            s3.create_bucket().bucket(bucket).set_create_bucket_configuration(elsewhere).send().await.map_err(refusal)?;
        }
        "head_bucket" => {
            s3.head_bucket().bucket(bucket).send().await.map_err(refusal)?;
        }
        "list_buckets" => {
            let got = s3.list_buckets().send().await.map_err(refusal)?;
            return Ok(json!({ "buckets": got.buckets().iter().map(|one| one.name()).collect::<Vec<_>>() }));
        }
        "bucket_location" => {
            let got = s3.get_bucket_location().bucket(bucket).send().await.map_err(refusal)?;
            return Ok(json!({ "region": got.location_constraint().map(|one| one.as_str()) }));
        }
        "delete_bucket" => {
            s3.delete_bucket().bucket(bucket).send().await.map_err(refusal)?;
        }

        "put" => return put(&s3, &v, ByteStream::from(v.body())).await,
        "put_file" => return put(&s3, &v, ByteStream::from_path(v.text("file")).await.unwrap()).await,
        "put_many" => {
            let uploads =
                v.folder().into_iter().map(|(key, body)| s3.put_object().bucket(&bucket).key(key).body(ByteStream::from(body)).send());
            stream::iter(uploads).buffer_unordered(8).try_collect::<Vec<_>>().await.map_err(refusal)?;
        }
        "get" => {
            let request = s3.get_object().bucket(bucket).key(key).set_range(v.get("range")).set_if_match(v.get("if_match"));
            let request = request.set_if_none_match(v.get("if_none_match")).set_version_id(v.get("version_id"));
            let got = request.send().await.map_err(refusal)?;
            let body = got.body.collect().await.map_err(|error| Refusal { code: None, status: None, message: error.to_string() })?;
            v.save(&body.into_bytes());
        }
        "head" => {
            let got = s3.head_object().bucket(bucket).key(key).send().await.map_err(refusal)?;
            return Ok(json!({
                "size": got.content_length(), "etag": got.e_tag(), "last_modified": got.last_modified().map(|one| one.to_string()),
                "content_type": got.content_type(), "cache_control": got.cache_control(), "metadata": got.metadata(),
                "content_disposition": got.content_disposition(), "content_language": got.content_language(),
            }));
        }
        "list" => {
            let request = s3.list_objects_v2().bucket(bucket).set_prefix(v.get("prefix")).set_delimiter(v.get("delimiter"));
            let mut pages = request.set_max_keys(v.number("page_size")).into_paginator().send();
            let (mut keys, mut prefixes) = (vec![], vec![]);
            while let Some(page) = pages.next().await {
                let page = page.map_err(refusal)?;
                keys.extend(page.contents().iter().map(|one| one.key().unwrap().to_string()));
                prefixes.extend(page.common_prefixes().iter().map(|one| one.prefix().unwrap().to_string()));
            }
            return Ok(json!({ "keys": keys, "prefixes": prefixes }));
        }

        "copy" => {
            let source = encoded(&format!("{bucket}/{}", v.text("source_key")));
            let mut request = s3.copy_object().bucket(bucket).key(key).copy_source(source);
            if v.0.get("replace").is_some() {
                let new = Values(v.0["replace"].clone());
                request = request.metadata_directive(MetadataDirective::Replace);
                request = request.set_content_type(new.get("content_type")).set_metadata(metadata(&new));
            }
            request.send().await.map_err(refusal)?;
        }
        "delete" => {
            let request = s3.delete_object().bucket(bucket).key(key).set_version_id(v.get("version_id"));
            let got = request.send().await.map_err(refusal)?;
            return Ok(json!({ "delete_marker": got.delete_marker(), "version_id": got.version_id() }));
        }
        "delete_many" => {
            let keys = v.texts("keys").into_iter().map(|key| ObjectIdentifier::builder().key(key).build().unwrap()).collect();
            let delete = Delete::builder().set_objects(Some(keys)).build().unwrap();
            let got = s3.delete_objects().bucket(bucket).delete(delete).send().await.map_err(refusal)?;
            return Ok(json!({ "deleted": got.deleted().iter().map(|one| one.key()).collect::<Vec<_>>() }));
        }

        "create_upload" => {
            let request = s3.create_multipart_upload().bucket(bucket).key(key);
            let got = request.set_content_type(v.get("content_type")).set_metadata(metadata(&v)).send().await.map_err(refusal)?;
            return Ok(json!({ "upload_id": got.upload_id() }));
        }
        "upload_part" => {
            let request = s3.upload_part().bucket(bucket).key(key).upload_id(v.text("upload_id")).set_part_number(v.number("part"));
            let got = request.body(ByteStream::from(v.body())).send().await.map_err(refusal)?;
            return Ok(json!({ "etag": got.e_tag() }));
        }
        "list_parts" => {
            let got = s3.list_parts().bucket(bucket).key(key).upload_id(v.text("upload_id")).send().await.map_err(refusal)?;
            let part = |one: &aws_sdk_s3::types::Part| json!({ "part": one.part_number(), "etag": one.e_tag(), "size": one.size() });
            return Ok(json!({ "parts": got.parts().iter().map(part).collect::<Vec<_>>() }));
        }
        "complete_upload" => {
            let part = |one: &Value| {
                let one = Values(one.clone());
                CompletedPart::builder().set_part_number(one.number("part")).e_tag(one.text("etag")).build()
            };
            let parts = v.0["parts"].as_array().unwrap().iter().map(part).collect();
            let done = CompletedMultipartUpload::builder().set_parts(Some(parts)).build();
            let request = s3.complete_multipart_upload().bucket(bucket).key(key).upload_id(v.text("upload_id"));
            let got = request.multipart_upload(done).send().await.map_err(refusal)?;
            return Ok(json!({ "etag": got.e_tag() }));
        }
        "abort_upload" => {
            s3.abort_multipart_upload().bucket(bucket).key(key).upload_id(v.text("upload_id")).send().await.map_err(refusal)?;
        }
        "list_uploads" => {
            let got = s3.list_multipart_uploads().bucket(bucket).send().await.map_err(refusal)?;
            let uploads = got.uploads().iter().map(|one| json!({ "key": one.key(), "upload_id": one.upload_id() }));
            return Ok(json!({ "uploads": uploads.collect::<Vec<_>>() }));
        }

        "presign" => {
            let expires = PresigningConfig::expires_in(Duration::from_secs(v.number("expires").unwrap() as u64)).unwrap();
            let address = match v.text("method").as_str() {
                "PUT" => s3.put_object().bucket(bucket).key(key).presigned(expires).await.map_err(refusal)?,
                _ => s3.get_object().bucket(bucket).key(key).presigned(expires).await.map_err(refusal)?,
            };
            return Ok(json!({ "url": address.uri() }));
        }
        "enable_versioning" => {
            let on = VersioningConfiguration::builder().status(BucketVersioningStatus::Enabled).build();
            s3.put_bucket_versioning().bucket(bucket).versioning_configuration(on).send().await.map_err(refusal)?;
        }
        "list_versions" => {
            let got = s3.list_object_versions().bucket(bucket).send().await.map_err(refusal)?;
            let versions = got.versions().iter();
            let versions = versions.map(|one| json!({ "key": one.key(), "version_id": one.version_id(), "latest": one.is_latest() }));
            let markers = got.delete_markers().iter();
            let markers = markers.map(|one| json!({ "key": one.key(), "version_id": one.version_id(), "latest": one.is_latest() }));
            return Ok(json!({ "versions": versions.collect::<Vec<_>>(), "markers": markers.collect::<Vec<_>>() }));
        }
        "put_tags" => {
            let tags = v.pairs("tags").into_iter().map(|(name, value)| Tag::builder().key(name).value(value).build().unwrap());
            let tagging = Tagging::builder().set_tag_set(Some(tags.collect())).build().unwrap();
            s3.put_object_tagging().bucket(bucket).key(key).tagging(tagging).send().await.map_err(refusal)?;
        }
        "get_tags" => {
            let got = s3.get_object_tagging().bucket(bucket).key(key).send().await.map_err(refusal)?;
            return Ok(json!({ "tags": got.tag_set().iter().map(|one| (one.key(), one.value())).collect::<HashMap<_, _>>() }));
        }
        other => return Err(Refusal { code: None, status: None, message: format!("the adapter has no operation {other}") }),
    }
    Ok(Value::Null)
}

/// The SDK sends a copy source as it is given, so the caller has to encode it.
fn encoded(text: &str) -> String {
    let plain = |byte: &u8| byte.is_ascii_alphanumeric() || b"/-_.~".contains(byte);
    text.bytes().map(|byte| if plain(&byte) { (byte as char).to_string() } else { format!("%{byte:02X}") }).collect()
}

#[tokio::main]
async fn main() {
    let s3 = Client::new(&aws_config::load_defaults(BehaviorVersion::latest()).await);
    serve(|operation, values| play(s3.clone(), operation, values)).await
}
