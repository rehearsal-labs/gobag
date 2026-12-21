import assert from 'node:assert/strict'
import { test } from 'node:test'
import { CreateBucketCommand, GetObjectCommand, PutObjectCommand, S3Client } from '@aws-sdk/client-s3'
import { Queue, Worker } from 'bullmq'
import Redis from 'ioredis'
import { Kafka, logLevel, Partitioners } from 'kafkajs'
import pg from 'pg'

// Each client reads its address from the environment that gobag run sets.

test('Postgres saves and reads a row', async () => {
  const client = new pg.Client({ connectionString: process.env.DATABASE_URL })
  await client.connect()
  await client.query('create table notes (id serial primary key, body text not null)')
  await client.query('insert into notes (body) values ($1)', ['hello'])
  const { rows } = await client.query('select body from notes')
  assert.deepEqual(rows, [{ body: 'hello' }])
  await client.end()
})

test('Redis saves a key, and BullMQ runs a job', async () => {
  const redis = new Redis(process.env.REDIS_URL)
  await redis.set('greeting', 'hello')
  assert.equal(await redis.get('greeting'), 'hello')
  await redis.quit()

  const connection = { url: process.env.REDIS_URL }
  const queue = new Queue('emails', { connection })
  const worker = new Worker('emails', async job => 'sent to ' + job.data.to, { connection })
  const result = new Promise((resolve, reject) => {
    worker.on('completed', (job, value) => resolve(value))
    worker.on('failed', (job, error) => reject(error))
  })
  await queue.add('welcome', { to: 'ada@example.com' })
  assert.equal(await result, 'sent to ada@example.com')
  await worker.close()
  await queue.close()
})

test('S3 saves and reads an object', async () => {
  const s3 = new S3Client()
  await s3.send(new CreateBucketCommand({ Bucket: 'uploads' }))
  await s3.send(new PutObjectCommand({ Bucket: 'uploads', Key: 'hello.txt', Body: 'hello' }))
  const object = await s3.send(new GetObjectCommand({ Bucket: 'uploads', Key: 'hello.txt' }))
  assert.equal(await object.Body.transformToString(), 'hello')
  s3.destroy()
})

test('Kafka delivers a message to a consumer group', async () => {
  const kafka = new Kafka({ brokers: process.env.KAFKA_BROKERS.split(','), logLevel: logLevel.WARN })
  const producer = kafka.producer({ createPartitioner: Partitioners.DefaultPartitioner })
  await producer.connect()
  await producer.send({ topic: 'orders', messages: [{ value: 'order 1' }] })
  const consumer = kafka.consumer({ groupId: 'billing' })
  await consumer.connect()
  await consumer.subscribe({ topic: 'orders', fromBeginning: true })
  const received = new Promise(resolve => {
    consumer.run({ eachMessage: async ({ message }) => resolve(message.value.toString()) })
  })
  assert.equal(await received, 'order 1')
  await consumer.disconnect()
  await producer.disconnect()
})
