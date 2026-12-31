import test from 'node:test'
import assert from 'node:assert/strict'
import { api, getToken, setToken, TOKEN_KEY } from '../src/api.ts'

test('新登录默认使用当前会话，用户选择后才持久化', async (t) => {
  for (const name of ['sessionStorage', 'localStorage']) {
    const previous = Object.getOwnPropertyDescriptor(globalThis, name)
    const data = new Map()
    Object.defineProperty(globalThis, name, {
      configurable: true, value: {
        getItem: k => data.get(k) ?? null,
        setItem: (k, v) => data.set(k, v),
        removeItem: k => data.delete(k),
      },
    })
    t.after(() => {
      if (previous) Object.defineProperty(globalThis, name, previous)
      else delete globalThis[name]
    })
  }
  localStorage.setItem(TOKEN_KEY, 'legacy')
  assert.equal(getToken(), 'legacy')
  setToken('current')
  assert.equal(localStorage.getItem(TOKEN_KEY), null)
  assert.equal(sessionStorage.getItem(TOKEN_KEY), 'current')
  setToken('saved', true)
  assert.equal(sessionStorage.getItem(TOKEN_KEY), null)
  assert.equal(getToken(), 'saved')
  const keys = new Set()
  t.mock.method(globalThis, 'fetch', async (_, init) => {
    const key = init.headers['Idempotency-Key']
    assert.match(key, /^[\da-f]{32}$/)
    keys.add(key)
    return Response.json({})
  })
  await api('POST', '/shop/buy', { plan_id: 1 })
  await api('POST', '/shop/buy', { plan_id: 1 })
  assert.equal(keys.size, 2)
  setToken(null)
  assert.equal(getToken(), null)
  Object.defineProperty(globalThis, 'sessionStorage', { configurable: true, get: () => { throw new Error('storage disabled') } })
  setToken('transient')
  assert.equal(getToken(), 'transient')
  assert.equal(localStorage.getItem(TOKEN_KEY), null)
  setToken(null)
})
