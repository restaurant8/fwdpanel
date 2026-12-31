// node --experimental-strip-types --test test/nodeProxyPrefs.mjs
import test from 'node:test'
import assert from 'node:assert/strict'
import { validateProxyLink } from '../src/nodeInstall.ts'
import { nodeProxyStore, withoutInstallProxy } from '../src/nodeProxyPrefs.ts'

const panel = 'https://panel.invalid'
const user = { id: 2, created_at: '2026-01-02T03:04:05Z' }
const group = { id: 4, type: 'in', token: 'private-group-token' }
const installProxyURL = 'socks5://tester:private@demo.invalid:1080'
const communicationURL = 'trojan://private@demo.invalid:443?sni=demo.invalid'
const reuse = { installProxy: true, installProxyURL, communication: 'reuse' }

function fixture() {
  const entries = new Map()
  const storage = {
    getItem: key => entries.get(key) ?? null,
    setItem: (key, value) => entries.set(key, value),
    removeItem: key => entries.delete(key),
  }
  const open = (origin = panel, account = user, device = group) =>
    nodeProxyStore(origin, account, device, validateProxyLink, storage)
  return { entries, storage, open, store: open() }
}

test('reads never write and proxy preferences are isolated by site, account and group', () => {
  const { entries, open, store } = fixture()
  assert.deepEqual(store.read(), {})
  assert.equal(entries.size, 0)
  store.save(reuse, false)
  assert.deepEqual(open().read(), { saved: reuse })
  assert.doesNotMatch(store.key, /private|demo\.invalid/)
  for (const other of [
    open('https://other.invalid'), open(panel, { ...user, id: 3 }),
    open(panel, { ...user, created_at: '2026-02-02T03:04:05Z' }),
    open(panel, user, { ...group, id: 5 }), open(panel, user, { ...group, type: 'out' }),
  ]) assert.deepEqual(other.read(), {})
  const second = open(panel, user, { ...group, type: 'out' })
  second.save({ installProxy: false, communication: 'prompt' }, false)
  store.remove()
  assert.deepEqual(open().read(), {})
  assert.equal(second.read().saved.communication, 'prompt')
})

test('only active, validated proxy fields survive a save or reload', () => {
  const { entries, store } = fixture()
  const opts = { ...reuse, installProxyURL: '  ' + installProxyURL + ' ', communication: 'preset',
    communicationURL, token: group.token, update: true, route: 'overseas', service: 'node123' }
  store.save(opts, false)
  assert.deepEqual(JSON.parse(entries.get(store.key)), { ...reuse, communication: 'preset', communicationURL })
  store.save({ ...opts, installProxy: false, communication: 'prompt' }, false)
  assert.deepEqual(JSON.parse(entries.get(store.key)), { installProxy: false, communication: 'prompt' })
  store.save({ ...opts, communication: 'preserve' }, false)
  assert.deepEqual(store.read().saved, { ...reuse, communication: 'preserve' })
  entries.set(store.key, JSON.stringify({ ...reuse, update: true, service: 'unexpected', communicationURL }))
  assert.deepEqual(store.read().saved, reuse)
})

test('offline and upgrade forms keep communication when downloads are disabled', () => {
  const { store } = fixture()
  store.save(reuse, false)
  const offline = withoutInstallProxy(store.read().saved)
  assert.deepEqual(offline, { installProxy: false, communication: 'preset', communicationURL: installProxyURL })
  store.save(offline, true)
  assert.deepEqual(store.read().saved, reuse)
  store.save({ ...offline, communicationURL, update: true }, true)
  assert.deepEqual(store.read().saved, { ...reuse, communication: 'preset', communicationURL })
  const prompt = store.save({ ...reuse, installProxyURL: '' }, false)
  assert.deepEqual(withoutInstallProxy(prompt), { installProxy: false, communication: 'prompt' })
  store.remove()
  store.save({ ...offline, communicationURL }, true)
  assert.deepEqual(store.read().saved, { installProxy: false, communication: 'preset', communicationURL })
})

test('invalid or destructive preferences cannot replace a saved proxy or silently select a direct connection', () => {
  const { entries, store } = fixture()
  for (const bad of [
    { ...reuse, installProxyURL: communicationURL },
    { ...reuse, communication: 'preset', communicationURL: '' },
    { ...reuse, communication: 'preset', communicationURL: 'bad://private' },
    { ...reuse, communication: 'clear' }, { ...reuse, communication: 'unknown' },
    { ...reuse, installProxy: false }, { ...reuse, installProxy: 'false' },
  ]) {
    store.save(reuse, false)
    assert.throws(() => store.save(bad, false), e => !e.message.includes('private'))
    assert.deepEqual(store.read().saved, reuse)
    entries.set(store.key, JSON.stringify(bad))
    const { error, saved } = store.read()
    assert.ok(error)
    assert.doesNotMatch(error, /private/)
    assert.equal(saved, undefined)
  }
  entries.set(store.key, '{invalid private json')
  assert.match(store.read().error, /无法读取/)
  assert.throws(() => store.save({ installProxy: false, communication: 'prompt' }, true))
  store.remove()
  assert.deepEqual(store.read(), {})
})

test('the UI receives generic storage errors without browser exception contents', () => {
  const { storage, store } = fixture()
  storage.getItem = storage.setItem = storage.removeItem = () => { throw new Error('private') }
  assert.doesNotMatch(store.read().error, /private/)
  assert.throws(() => store.save(reuse, false), /无法记住代理/)
  assert.throws(() => store.remove(), /无法删除代理/)
})
