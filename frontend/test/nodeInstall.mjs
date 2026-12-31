// node --experimental-strip-types --test test/nodeInstall.mjs (Node 22.6+)
import test from 'node:test'
import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { execFileSync, spawnSync } from 'node:child_process'
import { existsSync, mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { tmpdir } from 'node:os'
import { nodeArchs, parseManifest, installDefaults, nodeInstallCommand, validateProxyLink } from '../src/nodeInstall.ts'

const digest = data => createHash('sha256').update(data).digest('hex')
const group = { type: 'out', token: 'unpublished-test-key' }
const config = installDefaults({ node_overseas: 'https://fast.invalid', node_mirrors: 'https://copy.invalid' })
const render = (opts, manifest) => nodeInstallCommand(group, 'https://panel.invalid', false, true, manifest, { ...config, ...opts })
const sums = () => Object.fromEntries(['install.sh', ...nodeArchs.map(a=>'nodeclient_'+a)].map(f=>[f,digest(f)]))

test('reject bad mirrors, duplicate entries, missing digests and invalid service names', () => {
  const row = digest('test') + '  install.sh\n'
  assert.deepEqual({ ...parseManifest(row) }, { 'install.sh': digest('test') })
  assert.throws(() => parseManifest(row + row))
  assert.throws(() => parseManifest('invalid'))
  assert.throws(() => render({}, {}))
  for (const v of ['https://user:pw@target.invalid','https://bad.invalid/?id=x','http://bad.invalid','https://bad.invalid/$(exit)']) {
    assert.throws(() => render({mirrors:v},sums()))
  }
  assert.throws(() => render({update:true,service:'bad;exit'},sums()))
  assert.throws(() => render({route:'overseas',overseas:''},sums()))
  assert.throws(() => render({communication:'reuse'},sums()))
})

function fixture(t) {
  const root = mkdtempSync(join(tmpdir(),'node-setup-'))
  t.after(()=>rmSync(root,{recursive:true,force:true}))
  for (const cmd of ['apt-get', 'dnf', 'yum', 'systemctl'])
    writeFileSync(join(root,cmd),'#!/bin/bash\nexit 99\n',{mode:0o700})
  const runner = (script,input='') => spawnSync('bash',['-c',script],{
    cwd: root, encoding:'utf8',input,timeout:5000,
    env:{PATH:root+':/usr/bin:/bin:/sbin',HERE:root,NO_PROXY:'*',TMPDIR:root,CURL_CA_BUNDLE:join(root,'systemctl')}
  })
  return {root,runner}
}

test('pinned first script, fallback and hidden proxy input, without touching system services', t => {
  const {root,runner} = fixture(t)
  const script = [
    'set -eu',
    '[[ $NYA_PROXY == "$INSTALL_PROXY" && $NYA_PROXY == http://login:secret@127.0.0.1:8000 ]]',
    '[[ $TERMINAL = 0 && $CHECK_PANEL = 1 && $DOWNLOAD_ROUTE == overseas && $1 == rel_nodeclient ]]',
    '[[ $2 == "-o -t unpublished-test-key -u https://panel.invalid -recovery-ttl 6h" ]]',
    '[[ -n $NODE_SHA256_LINUX_AMD64 && -n $NODE_SHA256_LINUX_AMD64V3 && -n $NODE_SHA256_LINUX_ARM64 ]]',
    'echo installed',
  ].join('\n')
  writeFileSync(join(root,'script'),script)
  writeFileSync(join(root,'curl'),[
    '#!/bin/bash',
    '[[ $http_proxy == "$https_proxy" && -n $http_proxy && -z $NO_PROXY && "$*" != *secret* ]] || exit 80',
    'url="${!#}"',
    'while [[ $1 != -o ]]; do shift; done',
    'echo "$url" >> "$HERE/log"',
    'if [[ $url == https://fast.invalid/* ]]; then echo "echo CORRUPT" > "$2"; else cp "$HERE/script" "$2"; fi',
  ].join('\n'),{mode:0o700})
  const manifest = {...sums(),'install.sh':digest(script)}
  const cmd = render({route:'overseas',installProxy:true,communication:'reuse',ttl:'6h',checkPanel:true},manifest)
  const res = runner(cmd.replaceAll(' </dev/tty',''),'http://login:secret@127.0.0.1:8000\n')
  assert.equal(res.status,0,res.stderr)
  assert.match(res.stdout,/installed/)
  assert.doesNotMatch(res.stdout+res.stderr+cmd,/CORRUPT|:secret/)
  assert.deepEqual(readFileSync(join(root,'log'),'utf8').trim().split('\n'),[
    'https://fast.invalid/download/install.sh','https://copy.invalid/download/install.sh'])
})

test('offline upgrade checks the archive before extraction and omits the group key',t=>{
  const {root,runner} = fixture(t)
  mkdirSync(join(root,'nodeclient_pkg'))
  writeFileSync(join(root,'nodeclient_pkg/install.sh'),
    '[[ $NO_DOWNLOAD = 1 && $S = node42 && $1 = rel_nodeclient && $2 = update ]] || exit 2\necho upgraded')
  const archive='nodeclient_linux_arm64.tar.gz'
  execFileSync('tar',['czf',archive,'nodeclient_pkg'],{cwd:root})
  const manifest={...sums(),[archive]:digest(readFileSync(join(root,archive)))}
  const command=render({arch:'linux_arm64',update:true,service:'node42'},manifest)
  assert.doesNotMatch(command,/curl|unpublished-test-key/)
  const r=runner(command)
  assert.equal(r.status,0,r.stderr)
  assert.match(r.stdout,/upgraded/)
  writeFileSync(join(root,archive),'invalid')
  assert.notEqual(runner(command).status,0)
})

test('typed proxies are checked against the supported download and control protocols without leaking values',()=>{
  for (const link of ['http://u:p%23a@x:3128','https://[::1]/','socks5://localhost','socks5h://127.0.0.1:1080']) {
    for (const kind of ['install','communication']) assert.equal(validateProxyLink('  '+link+' ',kind),link)
  }
  for (const link of [
    'ss://'+btoa('aes-256-gcm:private@127.0.0.1:8388'),
    'ss://'+btoa('aes-128-gcm:private')+'@host:443#备注',
    'ss://chacha20-ietf-poly1305:private@host:443',
    'trojan://private@proxy.test:443?sni=proxy.test&type=tcp&alpn=h2,http%2F1.1#节点',
    'tuic://95d25fb6-f0ea-4e03-a120-31a68d3016ce:private@[::1]:443?type=quic&alpn=h3',
  ]) {
    assert.equal(validateProxyLink(link,'communication'),link)
    assert.throws(()=>validateProxyLink(link,'install'),/安装代理/)
  }
  for (const link of ['', 'http://', 'https://host:0', 'http://host:65536', 'http://host/path',
    'http://u:private@a\nb', 'http://user:private@host?bad=1', 'socks5://user:private@host:', 'http://host/path@other',
    'trojan://private@a?allowInsecure=1', 'trojan://private@a?security=none',
    'trojan://private@a?sni=a&serverName=b', 'trojan://a:b@x', 'http://private@',
    'tuic://private@host:443', 'ss://private@host', 'ss://aes-256-gcm:private@a:80?plugin=bad',
    'ftp://u:private@host', 'http://u:private@host:1%2F']) {
    assert.throws(()=>render({communication:'preset',communicationURL:link},sums()),
      err=>err.message.includes('通信代理')&&!err.message.includes('private'))
  }
})

test('preset URLs are literal bytes, isolated from curl arguments, stdout and the parent shell',t=>{
  const {root,runner}=fixture(t)
  const installProxyURL="socks5h://u:private';&$(touch${IFS}bad)!@proxy.invalid:1080"
  const communicationURL="trojan://private'%26$()@proxy.invalid:8443?sni=example.com#中文"
  const script='set -eu\nprintf "%s\\n%s" "${INSTALL_PROXY-unset}" "${NYA_PROXY-unset}" > "$HERE/result"\n'
  writeFileSync(join(root,'script'),script)
  writeFileSync(join(root,'curl'),[
    '#!/bin/bash','[[ $* != *private* && -z ${NYA_PROXY:-} && -z ${INSTALL_PROXY:-} ]] || exit 80',
    'printf %s "${https_proxy-unset}" > "$HERE/download"',
    'while [[ $1 != -o ]]; do shift; done','cp "$HERE/script" "$2"',
  ].join('\n'),{mode:0o700})
  for(const [installProxy,communication,persisted] of [
    [true,'preset',communicationURL], [false,'preset',communicationURL],
    [true,'reuse',installProxyURL], [true,'preserve','unset'], [false,'clear',''],
  ]){
    const cmd=render({installProxy,installProxyURL,communication,communicationURL},{...sums(),'install.sh':digest(script)})
    assert.doesNotMatch(cmd,/private|read -rsp/)
    const result=runner('set -e\n'+cmd+'\n[[ -z ${INSTALL_PROXY+x} && -z ${NYA_PROXY+x} ]]')
    assert.equal(result.status,0,result.stderr)
    assert.doesNotMatch(result.stdout+result.stderr,/private/)
    assert.equal(existsSync(join(root,'bad')),false)
    assert.equal(readFileSync(join(root,'download'),'utf8'),installProxy?installProxyURL:'unset')
    assert.equal(readFileSync(join(root,'result'),'utf8'),(installProxy?installProxyURL:'unset')+'\n'+persisted)
  }
})
