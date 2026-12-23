require 'aws-sdk-s3'
require 'json'

S3 = Aws::S3::Client.new
TRANSFER = Aws::S3::TransferManager.new(client: S3)
HEADERS = %i[content_type cache_control content_disposition content_language metadata].freeze

def pool(items, &work)
  queue = Queue.new
  items.each { |item| queue << item }
  queue.close
  Array.new(8) { Thread.new { while (item = queue.pop) do work.call(item) end } }.each(&:value)
end

def versions(list) = list.map { |one| { key: one.key, version_id: one.version_id, latest: one.is_latest } }

module Story
  module_function

  def version = { version: "aws-sdk-s3 #{Aws::S3::GEM_VERSION}" }

  def create_bucket(bucket:)
    region = S3.config.region
    elsewhere = region == 'us-east-1' ? {} : { create_bucket_configuration: { location_constraint: region } }
    S3.create_bucket(bucket:, **elsewhere)
    nil
  end

  def head_bucket(bucket:) = S3.head_bucket(bucket:) && nil
  def list_buckets = { buckets: S3.list_buckets.buckets.map(&:name) }
  def bucket_location(bucket:) = { region: S3.get_bucket_location(bucket:).location_constraint }
  def delete_bucket(bucket:) = S3.delete_bucket(bucket:) && nil

  def put(file:, **values)
    got = S3.put_object(body: File.binread(file), **values)
    { etag: got.etag, version_id: got.version_id }
  end

  def put_file(file:, **values)
    File.open(file, 'rb') { |body| S3.put_object(body:, **values) }
    nil
  end

  def put_stream(bucket:, key:, file:)
    IO.popen(['cat', file], 'rb') do |body|
      TRANSFER.upload_stream(bucket:, key:) { |out| IO.copy_stream(body, out) }
    end
    nil
  end

  def put_many(bucket:, prefix:, folder:)
    pool(Dir.children(folder)) { |name| put(bucket:, key: prefix + name, file: File.join(folder, name)) }
    nil
  end

  def get(file:, **values) = S3.get_object(response_target: file, **values) && nil

  def head(**values)
    got = S3.head_object(**values)
    { **HEADERS.to_h { |name| [name, got[name]] }, size: got.content_length, etag: got.etag, last_modified: got.last_modified }
  end

  def list(bucket:, prefix: nil, delimiter: nil, page_size: nil)
    pages = S3.list_objects_v2(bucket:, prefix:, delimiter:, max_keys: page_size)
    { keys: pages.flat_map { |page| page.contents.map(&:key) }, prefixes: pages.flat_map { |page| page.common_prefixes.map(&:prefix) } }
  end

  def copy(bucket:, key:, source_key:, replace: nil)
    extra = replace ? { metadata_directive: 'REPLACE', **replace } : {}
    S3.copy_object(bucket:, key:, copy_source: "#{bucket}/#{Seahorse::Util.uri_path_escape(source_key)}", **extra)
    nil
  end

  def delete(**values)
    got = S3.delete_object(**values)
    { delete_marker: got.delete_marker, version_id: got.version_id }
  end

  def delete_many(bucket:, keys:)
    { deleted: S3.delete_objects(bucket:, delete: { objects: keys.map { |key| { key: } } }).deleted.map(&:key) }
  end

  def create_upload(**values) = { upload_id: S3.create_multipart_upload(**values).upload_id }

  def upload_part(part:, file:, **values)
    { etag: S3.upload_part(part_number: part, body: File.binread(file), **values).etag }
  end

  def list_parts(**values)
    { parts: S3.list_parts(**values).parts.map { |one| { part: one.part_number, etag: one.etag, size: one.size } } }
  end

  def complete_upload(parts:, **values)
    done = { parts: parts.map { |one| { part_number: one[:part], etag: one[:etag] } } }
    { etag: S3.complete_multipart_upload(multipart_upload: done, **values).etag }
  end

  def abort_upload(**values) = S3.abort_multipart_upload(**values) && nil

  def list_uploads(bucket:)
    { uploads: S3.list_multipart_uploads(bucket:).uploads.map { |one| { key: one.key, upload_id: one.upload_id } } }
  end

  def presign(method:, bucket:, key:, expires:)
    { url: Aws::S3::Presigner.new(client: S3).presigned_url(:"#{method.downcase}_object", bucket:, key:, expires_in: expires) }
  end

  def enable_versioning(bucket:)
    S3.put_bucket_versioning(bucket:, versioning_configuration: { status: 'Enabled' })
    nil
  end

  def list_versions(bucket:)
    got = S3.list_object_versions(bucket:)
    { versions: versions(got.versions), markers: versions(got.delete_markers) }
  end

  def put_tags(bucket:, key:, tags:)
    S3.put_object_tagging(bucket:, key:, tagging: { tag_set: tags.map { |name, value| { key: name, value: } } })
    nil
  end

  def get_tags(**values) = { tags: S3.get_object_tagging(**values).tag_set.to_h { |tag| [tag.key, tag.value] } }
  def helper_upload(bucket:, key:, file:) = TRANSFER.upload_file(file, bucket:, key:) && nil
  def helper_download(bucket:, key:, file:) = TRANSFER.download_file(file, bucket:, key:) && nil

  def helper_copy(bucket:, key:, source_key:)
    Aws::S3::Object.new(bucket, key, client: S3).copy_from({ bucket:, key: source_key }, multipart_copy: true)
    nil
  end
end

$stdout.sync = true
$stdin.each_line do |line|
  values = JSON.parse(line, symbolize_names: true)
  # Names of metadata and tags stay as sent.
  %i[metadata tags].each { |name| values[name] = values[name].transform_keys(&:to_s) if values[name] }
  values[:replace][:metadata].transform_keys!(&:to_s) if values[:replace]
  answer = begin
    { ok: Story.public_send(values.delete(:op), **values) || {} }
  rescue Aws::S3::Errors::ServiceError => problem
    { error: { code: problem.code, status: problem.context.http_response.status_code, message: problem.message } }
  rescue StandardError => problem
    { error: { message: "#{problem.class}: #{problem.message}" } }
  end
  puts JSON.generate(answer)
end
