//! The story's operations with the object_store crate, set up from the environment.
use adapter::{Answer, Refusal, Values, serve};
use futures::{StreamExt, TryStreamExt, stream};
use object_store::aws::{AmazonS3, AmazonS3Builder};
use object_store::path::Path;
use object_store::signer::Signer;
use object_store::{
    Attribute, Attributes, Error, GetOptions, GetRange, ObjectStore, ObjectStoreExt, PutMode, PutMultipartOptions, PutOptions,
    WriteMultipart,
};
use serde_json::{Value, json};
use std::io::Read;
use std::process::{Command, Stdio};
use std::time::Duration;

/// object_store has errors of its own. These are the ones that stand for one S3 status.
fn refusal(error: Error) -> Refusal {
    let status = match error {
        Error::NotFound { .. } => Some(404),
        Error::AlreadyExists { .. } | Error::Precondition { .. } => Some(412),
        Error::NotModified { .. } => Some(304),
        _ => None,
    };
    let message = format!("{error}");
    let status = status.or_else(|| message.contains("416").then_some(416));
    Refusal { code: None, status, message }
}

fn attributes(v: &Values) -> Attributes {
    let names = [
        ("content_type", Attribute::ContentType),
        ("cache_control", Attribute::CacheControl),
        ("content_disposition", Attribute::ContentDisposition),
        ("content_language", Attribute::ContentLanguage),
    ];
    let mut all: Attributes = names.into_iter().filter_map(|(name, theirs)| v.get(name).map(|value| (theirs, value))).collect();
    for (name, value) in v.pairs("metadata") {
        all.insert(Attribute::Metadata(name.into()), value.into());
    }
    all
}

fn range(text: &str) -> GetRange {
    let (first, last) = text.strip_prefix("bytes=").unwrap().split_once('-').unwrap();
    match (first.parse(), last.parse::<u64>()) {
        (Ok(first), Ok(last)) => GetRange::Bounded(first..last + 1),
        (_, Ok(last)) => GetRange::Suffix(last),
        _ => panic!("range {text}"),
    }
}

async fn play(operation: String, v: Values) -> Answer {
    if operation == "version" {
        let lock = include_str!("../../Cargo.lock").split("name = \"object_store\"\nversion = \"").nth(1).unwrap();
        return Ok(json!({ "version": format!("object_store {}", lock.split('"').next().unwrap()) }));
    }
    let s3: AmazonS3 = AmazonS3Builder::from_env().with_bucket_name(v.text("bucket")).build().map_err(refusal)?;
    let key = Path::parse(v.text("key")).map_err(|error| refusal(error.into()))?;
    match operation.as_str() {
        "put" => {
            let mode = if v.get("if_none_match").is_some() { PutMode::Create } else { PutMode::Overwrite };
            let options = PutOptions { mode, attributes: attributes(&v), ..Default::default() };
            let got = s3.put_opts(&key, v.body().into(), options).await.map_err(refusal)?;
            return Ok(json!({ "etag": got.e_tag, "version_id": got.version }));
        }
        "put_file" => {
            let options = PutOptions { attributes: attributes(&v), ..Default::default() };
            s3.put_opts(&key, v.body().into(), options).await.map_err(refusal)?;
        }
        "put_stream" | "helper_upload" => {
            let mut cat = Command::new("cat").arg(v.text("file")).stdout(Stdio::piped()).spawn().unwrap();
            let options = PutMultipartOptions { attributes: attributes(&v), ..Default::default() };
            let mut upload = WriteMultipart::new(s3.put_multipart_opts(&key, options).await.map_err(refusal)?);
            let mut buffer = vec![0; 1 << 16];
            loop {
                match cat.stdout.as_mut().unwrap().read(&mut buffer).unwrap() {
                    0 => break,
                    size => upload.write(&buffer[..size]),
                }
            }
            upload.finish().await.map_err(refusal)?;
            cat.wait().unwrap();
        }
        "put_many" => {
            let uploads = v.folder().into_iter().map(|(key, body)| {
                let s3 = &s3;
                async move { s3.put(&Path::from(key), body.into()).await }
            });
            stream::iter(uploads).buffer_unordered(8).try_collect::<Vec<_>>().await.map_err(refusal)?;
        }
        "get" => {
            let options = GetOptions {
                range: v.get("range").map(|text| range(&text)),
                if_match: v.get("if_match"),
                if_none_match: v.get("if_none_match"),
                version: v.get("version_id"),
                ..Default::default()
            };
            let got = s3.get_opts(&key, options).await.map_err(refusal)?;
            v.save(&got.bytes().await.map_err(refusal)?);
        }
        "head" => {
            let got = s3.get_opts(&key, GetOptions { head: true, ..Default::default() }).await.map_err(refusal)?;
            let header = |name: Attribute| got.attributes.get(&name).map(|value| value.to_string());
            let metadata = got.attributes.iter().filter_map(|(name, value)| match name {
                Attribute::Metadata(name) => Some((name.to_string(), json!(value.to_string()))),
                _ => None,
            });
            return Ok(json!({
                "size": got.meta.size, "etag": got.meta.e_tag, "last_modified": got.meta.last_modified.to_rfc3339(),
                "content_type": header(Attribute::ContentType), "cache_control": header(Attribute::CacheControl),
                "content_disposition": header(Attribute::ContentDisposition), "content_language": header(Attribute::ContentLanguage),
                "metadata": metadata.collect::<serde_json::Map<_, _>>(),
            }));
        }
        "list" => {
            let prefix = v.get("prefix").map(Path::from);
            if v.get("delimiter").is_some() {
                let got = s3.list_with_delimiter(prefix.as_ref()).await.map_err(refusal)?;
                let keys: Vec<_> = got.objects.iter().map(|one| one.location.to_string()).collect();
                // The crate drops the slash at the end of a prefix.
                let prefixes: Vec<_> = got.common_prefixes.iter().map(|one| format!("{one}/")).collect();
                return Ok(json!({ "keys": keys, "prefixes": prefixes }));
            }
            let got: Vec<_> = s3.list(prefix.as_ref()).try_collect().await.map_err(refusal)?;
            return Ok(json!({ "keys": got.iter().map(|one| one.location.to_string()).collect::<Vec<_>>(), "prefixes": [] }));
        }
        "copy" => s3.copy(&Path::parse(v.text("source_key")).unwrap(), &key).await.map_err(refusal)?,
        "delete" => s3.delete(&key).await.map_err(refusal)?,
        "delete_many" => {
            let keys = v.texts("keys").into_iter().map(|key| Ok(Path::parse(key).unwrap()));
            let got: Vec<_> = s3.delete_stream(stream::iter(keys.collect::<Vec<_>>()).boxed()).try_collect().await.map_err(refusal)?;
            return Ok(json!({ "deleted": got.iter().map(|one| one.to_string()).collect::<Vec<_>>() }));
        }
        "presign" => {
            let expires = Duration::from_secs(v.number("expires").unwrap() as u64);
            let method = v.text("method").parse().unwrap();
            return Ok(json!({ "url": s3.signed_url(method, &key, expires).await.map_err(refusal)?.to_string() }));
        }
        other => return Err(Refusal { code: None, status: None, message: format!("the adapter has no operation {other}") }),
    }
    Ok(Value::Null)
}

#[tokio::main]
async fn main() {
    serve(play).await
}
