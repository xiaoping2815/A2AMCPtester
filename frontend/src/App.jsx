import React, { useState, useEffect, useCallback } from 'react'
import { ConfigProvider, Layout, Tabs, Table, Button, Modal, Form, Input, InputNumber, Select, Card, Tag, Space, Typography, message, Empty, Divider, Alert } from 'antd'
import {
  PlusOutlined, DeleteOutlined, PlayCircleOutlined, ToolOutlined,
  ExportOutlined, ApiOutlined, ThunderboltOutlined, HistoryOutlined,
  SyncOutlined, FolderOpenOutlined,
} from '@ant-design/icons'
import zhCN from 'antd/locale/zh_CN'

const { Header, Content } = Layout
const { Title, Text, Paragraph } = Typography
const { TextArea } = Input

const Go = window.go?.main?.App || {}
const call = async (m, ...a) => { try { return await Go[m](...a) } catch(e) { return 'ERROR: ' + e } }

// Go 后端 JSON 字段为 snake_case；AuthConfig 无 Label() 方法，需前端自行计算
const authLabel = (a) => {
  if (!a) return '无'
  if (a.type === 'bearer') return a.token ? 'Bearer' : 'Bearer(空)'
  if (a.type === 'oauth') return a.oauth?.access_token ? 'OAuth ✓' : 'OAuth(未授权)'
  return '无'
}

const copyText = async (t) => {
  try {
    await navigator.clipboard.writeText(t)
    message.success('已复制')
  } catch {
    message.info('请手动选中复制')
  }
}

export default function App() {
  const [config, setConfig] = useState(null)
  const [configPath, setConfigPath] = useState('')
  const [activeTab, setActiveTab] = useState('mcp')

  const refresh = useCallback(async () => {
    const cfg = await call('GetConfig')
    setConfig(cfg)
    setConfigPath(await call('GetConfigPath'))
  }, [])

  useEffect(() => { refresh() }, [refresh])

  const handleSave = async (newCfg) => {
    const err = await call('SaveConfig', newCfg)
    if (err) { message.error(err) } else { message.success('已保存'); refresh() }
  }

  if (!config) return <div style={{ padding: 40, textAlign: 'center' }}>加载中…</div>

  const items = [
    { key: 'mcp', label: 'MCP', children: <MCPPage config={config} onRefresh={refresh} onSave={handleSave} /> },
    { key: 'a2a', label: 'A2A', children: <A2APage config={config} onRefresh={refresh} onSave={handleSave} /> },
    { key: 'connector', label: '连接器', children: <ConnectorPage /> },
    { key: 'openai', label: 'OpenAI', children: <OpenAIPage config={config} onRefresh={refresh} onSave={handleSave} /> },
    { key: 'service', label: '服务', children: <ServicePage /> },
  ]

  return (
    <ConfigProvider locale={zhCN} theme={{ token: { colorPrimary: '#3b82f6', borderRadius: 8 } }}>
      <Layout style={{ height: '100vh' }}>
        <Header style={{ display: 'flex', alignItems: 'center', background: '#fff', borderBottom: '1px solid #e2e6ed', padding: '0 16px', height: 56, lineHeight: '56px', gap: 12 }}>
          <Title level={4} style={{ margin: 0, whiteSpace: 'nowrap', flexShrink: 0 }} title={configPath}>A2A / MCP 协议测试工具</Title>
          <Tag color="success" style={{ flexShrink: 0, margin: 0 }}>{config.profile || 'stable'}</Tag>
        </Header>
        <Content style={{ padding: 16, overflow: 'auto', background: '#f8f9fb' }}>
          <div style={{ display: 'block', marginBottom: 8 }}>
            {activeTab !== 'connector' && (
              <button
                type="button"
                style={{ padding: '4px 12px', borderRadius: 6, border: '1px solid #3b82f6', background: '#3b82f6', color: '#fff', cursor: 'pointer', marginRight: 8 }}
                onClick={async () => {
                  message.info(await call('ExportReport', activeTab === 'service' ? 'all' : activeTab === 'a2a' ? 'A2A' : activeTab === 'openai' ? 'OpenAI' : 'MCP'))
                }}
              >导出 HTML</button>
            )}
            <button
              type="button"
              style={{ padding: '4px 12px', borderRadius: 6, border: '1px solid #3b82f6', background: '#fff', color: '#3b82f6', cursor: 'pointer' }}
              onClick={async () => {
                const msg = await call('CheckUpdate')
                if (msg.includes('发现新版本')) {
                  Modal.confirm({
                    title: '发现新版本',
                    content: msg + '，是否立即下载更新？',
                    okText: '更新',
                    cancelText: '取消',
                    onOk: async () => {
                      const hide = message.loading('正在下载更新…', 0)
                      const result = await call('DownloadUpdate')
                      hide()
                      message.info(result)
                    },
                  })
                } else {
                  message.success(msg)
                }
              }}
            >检查更新</button>
          </div>
          <Tabs items={items} activeKey={activeTab} onChange={setActiveTab} />
        </Content>
      </Layout>
    </ConfigProvider>
  )
}

// ─── MCP 页 ────────────────────────────────────────────────────────────────

function MCPPage({ config, onRefresh }) {
  const [results, setResults] = useState({})
  const [oauthStates, setOauthStates] = useState({})
  const [toolTarget, setToolTarget] = useState(null)
  const [toolForm] = Form.useForm()
  const [modalOpen, setModalOpen] = useState(false)
  const [form] = Form.useForm()
  // OAuth 授权弹窗状态
  const [oauthOpen, setOauthOpen] = useState(false)
  const [oauthInfo, setOauthInfo] = useState({ state: 'idle', authURL: '', redirect: '', progress: '' })

  const serverList = config.mcp_servers || []

  const loadResults = useCallback(async () => {
    const r = {}
    for (const s of serverList) { r[s.id] = await call('GetResult', s.id) }
    setResults(r)
    const o = {}
    for (let i = 0; i < serverList.length; i++) {
      o[serverList[i].id] = await call('GetOAuthStatus', i)
    }
    setOauthStates(o)
  }, [config])

  useEffect(() => { loadResults() }, [loadResults])

  // 授权弹窗打开时轮询后端状态
  useEffect(() => {
    if (!oauthOpen) return
    let alive = true
    const tick = async () => {
      const raw = await call('GetOAuthPending')
      if (!alive || typeof raw !== 'string' || !raw.includes('\x01')) return
      const parts = raw.split('\x01')
      const [state, authURL, redirect, progress] = parts
      setOauthInfo({ state, authURL, redirect, progress })
      if (state === 'done') loadResults()
    }
    tick()
    const timer = setInterval(tick, 1500)
    return () => { alive = false; clearInterval(timer) }
  }, [oauthOpen, loadResults])

  const test = async (i) => {
    const msg = await call('TestMCP', i)
    if (msg?.startsWith('⚠')) { message.warning(msg); return }
    if (msg) { message.error(msg); return }
    message.success('测试完成'); loadResults()
  }

  const del = async (i) => { await call('DeleteMCPServer', i); onRefresh() }

  const startOAuth = async (i) => {
    setOauthInfo({ state: 'pending', authURL: '', redirect: '', progress: '正在启动授权流程…' })
    setOauthOpen(true)
    const msg = await call('StartOAuthAsync', i, 300)
    if (msg && msg !== '授权流程已启动') message.warning(msg)
  }

  const closeOAuth = async () => {
    setOauthOpen(false)
    await call('ClearOAuthPending')
  }

  const copyLink = async () => {
    try {
      await navigator.clipboard.writeText(oauthInfo.authURL)
      message.success('授权链接已复制')
    } catch {
      message.info('请手动选中复制')
    }
  }

  const refreshToken = async (i) => {
    const msg = await call('RefreshOAuth', i)
    message.info(msg)
    loadResults()
  }

  const probeOAuth = async () => {
    try {
      const v = await form.validateFields(['url'])
      const info = await call('OAuthProbe', v.url)
      Modal.info({ title: 'OAuth 能力探测', content: <pre style={{ whiteSpace: 'pre-wrap', fontSize: 12, maxHeight: 420, overflow: 'auto' }}>{info}</pre>, width: 780 })
    } catch { /* 校验未通过则忽略 */ }
  }

  const save = async () => {
    const v = await form.validateFields()
    const name = v.url ? v.url.replace(/^https?:\/\//, '').replace(/\/.*$/, '') : 'server'
    const obj = {
      id: '', name, url: v.url,
      auth: { type: v.auth || 'none', token: v.token || '' },
      protocol_version: v.ver || 'auto',
    }
    const err = await call('AddMCPServer', obj)
    if (err) { message.error(err); return }
    message.success('已添加'); setModalOpen(false); onRefresh()
  }

  const runTool = async () => {
    const v = await toolForm.validateFields()
    const r = await call('CallTool', toolTarget, v.tool, v.args || '{}')
    Modal.info({ title: '调用结果', content: <pre style={{ whiteSpace: 'pre-wrap', fontSize: 12 }}>{r}</pre>, width: 600 })
  }

  const columns = [
    { title: '状态', dataIndex: 'status', width: 74, render: (_, r) => {
      const txt = results[r.id] || ''
      return txt.includes('✅') ? <Tag color="success">成功</Tag> : txt.includes('❌') ? <Tag color="error">失败</Tag> : <Tag>未测</Tag>
    }},
    { title: '名称', dataIndex: 'name', width: 120, ellipsis: true },
    { title: 'URL', dataIndex: 'url', ellipsis: true },
    { title: '鉴权', dataIndex: 'auth', width: 128, render: (a, r) => {
      if (a?.type === 'oauth') {
        const st = oauthStates[r.id] || '未授权'
        const color = st.includes('已授权') ? 'success' : st.includes('过期') ? 'warning' : 'default'
        return <Tag color={color}>{st}</Tag>
      }
      return authLabel(a)
    }},
    { title: '操作', width: 290, render: (_, r, i) => (
      <Space size="small" wrap>
        <Button type="primary" size="small" icon={<PlayCircleOutlined />} onClick={() => test(i)}>测试</Button>
        {r.auth?.type === 'oauth' && (
          <Button size="small" onClick={() => startOAuth(i)}>授权</Button>
        )}
        {r.auth?.type === 'oauth' && oauthStates[r.id]?.includes('过期') && (
          <Button size="small" onClick={() => refreshToken(i)}>刷新</Button>
        )}
        <Button size="small" icon={<ToolOutlined />} onClick={() => setToolTarget(i)}>调用</Button>
        <Button size="small" danger icon={<DeleteOutlined />} onClick={() => del(i)} />
      </Space>
    )},
  ]

  return (
    <div>
      <Space style={{ marginBottom: 16 }}>
        <Button type="primary" icon={<PlusOutlined />} onClick={() => { form.resetFields(); setModalOpen(true) }}>添加 Server</Button>
        <Text type="secondary">共 {serverList.length} 个</Text>
      </Space>

      <Table
        dataSource={serverList}
        columns={columns}
        rowKey="id"
        size="small"
        pagination={false}
        style={{ marginBottom: 16 }}
        locale={{ emptyText: '暂无 MCP Server，点上方「添加 Server」新建' }}
      />

      {toolTarget !== null && (
        <Card title={`试调用工具（目标: ${serverList[toolTarget]?.name}）`} size="small" style={{ marginBottom: 16 }}
          extra={<Button size="small" onClick={() => setToolTarget(null)}>收起</Button>}>
          <Form form={toolForm} layout="inline" onFinish={runTool}>
          <Form.Item name="tool" label="工具名" rules={[{ required: true }]}><Input placeholder="echo" /></Form.Item>
          <Form.Item name="args" label="参数 JSON"><TextArea rows={2} placeholder="{}" style={{ width: 300 }} /></Form.Item>
          <Form.Item><Button type="primary" htmlType="submit" icon={<ThunderboltOutlined />}>执行调用</Button></Form.Item>
          </Form>
        </Card>
      )}

      <Card title="测试结果" size="small">
        {serverList.filter(s => results[s.id]).map(s => (
          <pre key={s.id} style={{ background: '#fafbfc', border: '1px solid #eef1f6', borderRadius: 6, padding: 12, fontSize: 12, fontFamily: 'ui-monospace, Consolas, monospace', marginBottom: 8, maxHeight: 300, overflow: 'auto' }}>
            {results[s.id]}
          </pre>
        ))}
        {!serverList.some(s => results[s.id]) && <Empty description="暂无结果，点击测试运行" />}
      </Card>

      <Modal title="新增 MCP Server" open={modalOpen} onOk={save} onCancel={() => setModalOpen(false)} width={540} okText="添加" cancelText="取消">
          <Form form={form} layout="vertical">
            <Form.Item name="url" label="URL" rules={[{ required: true, message: '请填写 URL' }]}>
              <Input placeholder="https://host/mcp" />
            </Form.Item>
            <Form.Item name="auth" label="鉴权方式" initialValue="none">
              <Select options={[
                { value: 'none', label: '无鉴权' },
                { value: 'bearer', label: 'Bearer Token' },
                { value: 'oauth', label: 'OAuth（添加后点「授权」登录）' },
              ]} />
            </Form.Item>
            <Form.Item name="token" label="Token（仅 Bearer 需要，支持 env:）"><Input placeholder="env:TOKEN" /></Form.Item>
            <Form.Item name="ver" label="协议版本"><Input placeholder="auto" /></Form.Item>
            <div style={{ marginTop: -4 }}>
              <Button size="small" onClick={probeOAuth}>探测 OAuth 支持</Button>
              <Text type="secondary" style={{ marginLeft: 8, fontSize: 12 }}>先填 URL，可检查是否支持 OAuth / DCR</Text>
            </div>
          </Form>
      </Modal>

      <Modal
        title="OAuth 授权"
        open={oauthOpen}
        onCancel={closeOAuth}
        footer={<Button onClick={closeOAuth}>关闭</Button>}
        width={700}
      >
        <div style={{ padding: '4px 0' }}>
          <Alert
            type={oauthInfo.state === 'done' ? (oauthInfo.progress?.startsWith('✅') ? 'success' : 'error') : 'info'}
            showIcon
            message={oauthInfo.progress || '准备中…'}
            style={{ marginBottom: 12 }}
          />
          {oauthInfo.authURL ? (
            <>
              <Text type="secondary" style={{ fontSize: 12 }}>请打开下面链接完成登录授权（浏览器应已自动弹出）：</Text>
              <TextArea
                value={oauthInfo.authURL}
                readOnly
                autoSize={{ minRows: 3, maxRows: 6 }}
                style={{ marginTop: 6, marginBottom: 8, fontSize: 12, fontFamily: 'ui-monospace, Consolas, monospace' }}
              />
              <Space>
                <Button size="small" onClick={copyLink}>复制链接</Button>
                <Button size="small" onClick={() => copyText(oauthInfo.redirect)}>复制回调地址</Button>
              </Space>
              <Paragraph type="secondary" style={{ fontSize: 12, marginTop: 10, marginBottom: 0 }}>
                授权成功后浏览器会跳到 <code>{oauthInfo.redirect}</code>，工具会自动接收并保存凭据。
                链接过期时关闭窗口重新点「授权」即可生成新链接。
              </Paragraph>
            </>
          ) : (
            <Text type="secondary" style={{ fontSize: 12 }}>正在发现授权服务器并注册客户端，请稍候…</Text>
          )}
        </div>
      </Modal>
    </div>
  )
}

// ─── A2A 页 ────────────────────────────────────────────────────────────────

function A2APage({ config, onRefresh }) {
  const [results, setResults] = useState({})
  const [modalOpen, setModalOpen] = useState(false)
  const [form] = Form.useForm()

  const agentList = config.a2a_agents || []

  const loadResults = useCallback(async () => {
    const r = {}
    for (const a of agentList) { r[a.id] = await call('GetResult', a.id) }
    setResults(r)
  }, [config])

  useEffect(() => { loadResults() }, [loadResults])

  const test = async (i) => {
    const msg = await call('TestA2A', i)
    if (msg?.startsWith('⚠')) { message.warning(msg); return }
    if (msg) { message.error(msg); return }
    message.success('测试完成'); loadResults()
  }

  const del = async (i) => { await call('DeleteA2AAgent', i); onRefresh() }

  const save = async () => {
    const v = await form.validateFields()
    const name = v.url ? v.url.replace(/^https?:\/\//, '').replace(/\/.*$/, '') : 'agent'
    const obj = {
      id: '', name, url: v.url,
      auth: { type: v.auth || 'none', token: v.token || '' },
    }
    const err = await call('AddA2AAgent', obj)
    if (err) { message.error(err) } else { message.success('已添加'); setModalOpen(false); onRefresh() }
  }

  const columns = [
    { title: '状态', dataIndex: 'status', width: 80, render: (_, r) => {
      const txt = results[r.id] || ''
      return txt.includes('✅') ? <Tag color="success">成功</Tag> : txt.includes('❌') ? <Tag color="error">失败</Tag> : <Tag>未测</Tag>
    }},
    { title: '名称', dataIndex: 'name', width: 140, ellipsis: true },
    { title: 'URL', dataIndex: 'url', ellipsis: true },
    { title: '鉴权', dataIndex: 'auth', width: 80, render: a => authLabel(a) },
    { title: '操作', width: 120, render: (_, r, i) => (
      <Space size="small">
        <Button type="primary" size="small" icon={<PlayCircleOutlined />} onClick={() => test(i)}>测试</Button>
        <Button size="small" danger icon={<DeleteOutlined />} onClick={() => del(i)} />
      </Space>
    )},
  ]

  return (
    <div>
      <Space style={{ marginBottom: 16 }}>
        <Button type="primary" icon={<PlusOutlined />} onClick={() => { form.resetFields(); setModalOpen(true) }}>添加 Agent</Button>
        <Text type="secondary">共 {agentList.length} 个</Text>
      </Space>

      <Table
        dataSource={agentList}
        columns={columns}
        rowKey="id"
        size="small"
        pagination={false}
        style={{ marginBottom: 16 }}
        locale={{ emptyText: '暂无 A2A Agent，点上方「添加 Agent」新建' }}
      />

      <Card title="测试结果" size="small">
        {agentList.filter(a => results[a.id]).map(a => (
          <pre key={a.id} style={{ background: '#fafbfc', border: '1px solid #eef1f6', borderRadius: 6, padding: 12, fontSize: 12, fontFamily: 'ui-monospace, Consolas, monospace', marginBottom: 8, maxHeight: 300, overflow: 'auto' }}>
            {results[a.id]}
          </pre>
        ))}
        {!agentList.some(a => results[a.id]) && <Empty description="暂无结果" />}
      </Card>

      <Modal title="新增 A2A Agent" open={modalOpen} onOk={save} onCancel={() => setModalOpen(false)} width={500} okText="添加" cancelText="取消">
          <Form form={form} layout="vertical">
            <Form.Item name="url" label="URL" rules={[{ required: true, message: '请填写 URL' }]}>
              <Input placeholder="http://agent-host" />
            </Form.Item>
            <Form.Item name="auth" label="鉴权" initialValue="none"><Select options={[{value:'none',label:'无鉴权'},{value:'bearer',label:'Bearer'}]} /></Form.Item>
            <Form.Item name="token" label="Token（支持 env:）"><Input placeholder="env:TOKEN" /></Form.Item>
          </Form>
      </Modal>
    </div>
  )
}

// ─── OpenAI 页 ─────────────────────────────────────────────────────────────

function OpenAIPage({ config, onSave }) {
  const [modalOpen, setModalOpen] = useState(false)
  const [form] = Form.useForm()

  const cfgList = config.openai_configs || []

  const save = async () => {
    const v = await form.validateFields()
    const newCfg = JSON.parse(JSON.stringify(config))
    newCfg.openai_configs = newCfg.openai_configs || []
    const name = v.base ? v.base.replace(/^https?:\/\//, '').replace(/\/.*$/, '') : 'llm'
    newCfg.openai_configs.push({
      id: '', name, base_url: v.base, api_key: v.key || '', model: v.model || '',
      temperature: parseFloat(v.temp) || 0.7, max_tokens: parseInt(v.max) || 0, system_prompt: '',
    })
    onSave(newCfg)
    setModalOpen(false)
  }

  const del = async (i) => {
    const newCfg = JSON.parse(JSON.stringify(config))
    newCfg.openai_configs.splice(i, 1)
    onSave(newCfg)
  }

  const columns = [
    { title: '名称', dataIndex: 'name', ellipsis: true },
    { title: '模型', dataIndex: 'model' },
    { title: 'Base URL', dataIndex: 'base_url', ellipsis: true },
    { title: '操作', width: 80, render: (_, r, i) => <Button danger size="small" icon={<DeleteOutlined />} onClick={() => del(i)} /> },
  ]

  return (
    <div>
      <Space style={{ marginBottom: 16 }}>
        <Button type="primary" icon={<PlusOutlined />} onClick={() => { form.resetFields(); setModalOpen(true) }}>添加模型</Button>
        <Text type="secondary">共 {cfgList.length} 个（辅助功能）</Text>
      </Space>
      <Table
        dataSource={cfgList}
        columns={columns}
        rowKey="id"
        size="small"
        pagination={false}
        style={{ marginBottom: 16 }}
        locale={{ emptyText: '暂无模型配置' }}
      />
      <Card title="大模型 → A2A 对话" size="small">
          <Paragraph type="secondary">先用当前模型生成内容，再通过 A2A message/send 发给目标 Agent</Paragraph>
          <TextArea rows={3} placeholder="输入要发送的内容" style={{ marginBottom: 8 }} />
          <Button type="primary" icon={<ThunderboltOutlined />}>发送</Button>
        </Card>
      <Modal title="新增大模型配置" open={modalOpen} onOk={save} onCancel={() => setModalOpen(false)} width={500} okText="添加" cancelText="取消">
          <Form form={form} layout="vertical">
            <Form.Item name="base" label="Base URL" rules={[{ required: true, message: '请填写 Base URL' }]}><Input placeholder="https://api.openai.com/v1" /></Form.Item>
            <Form.Item name="key" label="API Key（支持 env:）"><Input placeholder="env:OPENAI_KEY" /></Form.Item>
            <Form.Item name="model" label="模型名"><Input placeholder="gpt-4o" /></Form.Item>
            <Form.Item name="temp" label="temperature"><Input placeholder="0.7" /></Form.Item>
            <Form.Item name="max" label="max_tokens（0 = 不传）"><Input placeholder="0" /></Form.Item>
          </Form>
        </Modal>
    </div>
  )
}

// ─── 连接器校验页 ──────────────────────────────────────────────────────────

function ConnectorPage() {
  const [loading, setLoading] = useState(false)
  const [report, setReport] = useState(null)
  const [spec, setSpec] = useState('workbuddy')

  const pickAndValidate = async () => {
    setLoading(true)
    try {
      const msg = await call('PickAndValidateConnector', spec)
      if (!msg) { setLoading(false); return } // 用户取消
      const rep = await call('GetConnectorReport')
      if (rep && typeof rep === 'object') setReport(rep)
      if (rep?.ok) message.success('校验通过')
      else if (rep) message.warning(`发现 ${rep.errors} 个阻断性问题`)
    } catch (e) {
      message.error('校验失败: ' + e)
    } finally {
      setLoading(false)
    }
  }

  const levelMeta = {
    error: { color: 'red', label: '阻断', icon: '❌' },
    warn: { color: 'orange', label: '警告', icon: '⚠️' },
    info: { color: 'blue', label: '提示', icon: 'ℹ️' },
  }

  const issueColumns = [
    { title: '等级', dataIndex: 'level', width: 82, render: (v) => {
      const m = levelMeta[v] || levelMeta.info
      return <Tag color={m.color}>{m.label}</Tag>
    }},
    { title: '规则', dataIndex: 'rule', width: 96, render: v => <code style={{ fontSize: 12 }}>{v}</code> },
    { title: '位置', dataIndex: 'field', width: 200, ellipsis: true, render: v => <span style={{ fontSize: 12, color: '#59616e' }}>{v}</span> },
    { title: '问题', dataIndex: 'msg', render: v => <span style={{ fontSize: 13 }}>{v}</span> },
    { title: '修复建议', dataIndex: 'advice', render: v => <span style={{ fontSize: 12, color: '#6b7280' }}>{v}</span> },
  ]

  const scoreColor = !report ? '#8b95a5' : report.score >= 90 ? '#10b981' : report.score >= 60 ? '#f59e0b' : '#ef4444'
  const specLabel = (s) => s === 'ta' ? 'TeleAgent（TA）' : 'WorkBuddy'

  return (
    <div>
      <Card size="small" style={{ marginBottom: 16 }}>
        <Space direction="vertical" size="small" style={{ width: '100%' }}>
          <Space wrap align="center">
            <Text strong style={{ fontSize: 13 }}>规范类型：</Text>
            <Select
              value={spec}
              onChange={setSpec}
              style={{ width: 180 }}
              options={[
                { value: 'workbuddy', label: 'WorkBuddy' },
                { value: 'ta', label: 'TeleAgent（TA）' },
              ]}
            />
            <Button type="primary" icon={<FolderOpenOutlined />} loading={loading} onClick={pickAndValidate}>
              选择 Connector 包（.zip）
            </Button>
          </Space>
          {report && (
            <Text type="secondary" style={{ fontSize: 12 }}>{report.zip_path}</Text>
          )}
          <Text type="secondary" style={{ fontSize: 12 }}>
            {spec === 'ta'
              ? '按《TeleAgent Connector 第三方开发者对接规范 v1.0》校验：_cn 中文后缀、auth_mode 仅 token、服务端 OAuth 由客户端托管、目录名与 Server key 必须等于 source。'
              : '按 WorkBuddy 开放平台《连接器》规范校验：_zh 中文后缀、支持 server-side OAuth 与 server_auth、DCR/PKCE 端点要求。'}
            只做格式校验，字段内容允许为空。全部本地解析，不上传任何文件。
          </Text>
        </Space>
      </Card>

      {!report && (
        <Card size="small">
          <Empty description="尚未校验，选择规范类型后点击上方按钮选择 zip 包" />
        </Card>
      )}

      {report && (
        <>
          <Card size="small" style={{ marginBottom: 16 }}>
            <Space size="large" wrap align="center">
              <div style={{ textAlign: 'center' }}>
                <div style={{ fontSize: 32, fontWeight: 700, color: scoreColor, lineHeight: 1.1 }}>
                  {report.score}
                </div>
                <div style={{ fontSize: 12, color: '#8b95a5' }}>评分</div>
              </div>
              <Divider type="vertical" style={{ height: 48 }} />
              <div>
                <Space size="small" wrap>
                  <Tag color={report.ok ? 'success' : 'error'}>
                    {report.ok ? '可以提交' : '需修复'}
                  </Tag>
                  <Tag color="red">阻断 {report.errors}</Tag>
                  <Tag color="orange">警告 {report.warnings}</Tag>
                  <Tag color="blue">{report.spec === 'ta' ? 'TA 规范' : 'WorkBuddy 规范'}</Tag>
                  <Tag>{report.scheme === 'mcp' ? 'MCP + Skill' : report.scheme === 'cli' ? 'CLI + Skill' : report.scheme === 'skill-only' ? 'Skill Only' : '未知方案'}</Tag>
                </Space>
                <div style={{ marginTop: 8, fontSize: 13 }}>
                  <Text strong>{report.app_name || '-'}</Text>
                  <Text type="secondary"> · source: </Text>
                  <code style={{ fontSize: 12 }}>{report.source || '-'}</code>
                  <Text type="secondary"> · v</Text>
                  <Text>{report.version || '-'}</Text>
                </div>
                <div style={{ marginTop: 4, fontSize: 13 }}>{report.summary}</div>
              </div>
            </Space>
          </Card>

          {report.issues?.length > 0 ? (
            <Card title={`问题清单（${report.issues.length}）`} size="small" style={{ marginBottom: 16 }}>
              <Table
                dataSource={report.issues.map((x, i) => ({ ...x, key: i }))}
                columns={issueColumns}
                size="small"
                pagination={false}
                rowKey="key"
                scroll={{ x: 900 }}
              />
            </Card>
          ) : (
            <Card size="small" style={{ marginBottom: 16 }}>
              <Alert type="success" showIcon message="全部检查项通过，未发现问题" />
            </Card>
          )}

          <Card title={`包内文件（${report.files?.length || 0}）`} size="small">
            <div style={{ maxHeight: 260, overflow: 'auto' }}>
              {(report.files || []).map((f, i) => (
                <div key={i} style={{ fontSize: 12, fontFamily: 'ui-monospace, Consolas, monospace', padding: '3px 0', borderBottom: '1px solid #f0f0f0', display: 'flex', justifyContent: 'space-between' }}>
                  <span>{f.path}</span>
                  <span style={{ color: '#8b95a5' }}>{f.size > 1024 ? (f.size / 1024).toFixed(1) + ' KB' : f.size + ' B'}</span>
                </div>
              ))}
            </div>
          </Card>
        </>
      )}
    </div>
  )
}

// ─── 服务页 ────────────────────────────────────────────────────────────────

function ServicePage() {
  const [status, setStatus] = useState('')
  const [history, setHistory] = useState([])
  const [form] = Form.useForm()

  const refresh = useCallback(async () => {
    setStatus(await call('GetServerStatus'))
    const h = await call('GetHistory', 8)
    setHistory(Array.isArray(h) ? h : [])
  }, [])

  useEffect(() => { refresh() }, [refresh])

  const start = async () => {
    const v = await form.validateFields()
    const msg = await call('StartServer', parseInt(v.port) || 7801, v.bind || '127.0.0.1', v.token || '')
    message.info(msg); refresh()
  }

  const stop = async () => { await call('StopServer'); refresh() }

  return (
    <div>
      <Card title="内置 MCP Server（对外提供服务）" size="small" style={{ marginBottom: 16 }}>
        <Paragraph type="secondary">本程序可作为 MCP 服务端被其他 Agent 调用；默认只监听本机。</Paragraph>
        <Form form={form} layout="inline" onFinish={start} style={{ marginBottom: 16 }} initialValues={{ bind: '127.0.0.1', port: 7801 }}>
          <Form.Item name="bind" label="监听地址"><Input style={{ width: 150 }} /></Form.Item>
          <Form.Item name="port" label="端口" rules={[{ required: true, message: '请填写端口' }]}><InputNumber min={1} max={65535} /></Form.Item>
          <Form.Item name="token" label="Token"><Input placeholder="留空则不鉴权" style={{ width: 200 }} /></Form.Item>
          <Form.Item><Button type="primary" htmlType="submit" icon={<ApiOutlined />}>启动服务</Button></Form.Item>
          <Form.Item><Button onClick={stop}>停止服务</Button></Form.Item>
        </Form>
        <Alert message={status || '未启动'} type={status?.includes('运行中') ? 'success' : 'info'} showIcon />
      </Card>

      <Card title="对外工具清单" size="small" style={{ marginBottom: 16 }}>
        <pre style={{ fontSize: 12, fontFamily: 'ui-monospace, Consolas, monospace', color: '#59616e' }}>
{`list_targets     列出配置里的 MCP / A2A 目标
check_mcp        测试一个 MCP Server
check_a2a        测试一个 A2A Agent
call_mcp_tool    试调用工具（tools/call）
run_all          批量测试全部目标
export_report    批量测试并导出 HTML 报告`}
        </pre>
      </Card>

      <Card title="其他 Agent 的调用方式" size="small" style={{ marginBottom: 16 }}>
        <pre style={{ fontSize: 12, fontFamily: 'ui-monospace, Consolas, monospace', color: '#59616e' }}>
{`{
  "mcpServers": {
    "a2amcp-tester": { "url": "http://127.0.0.1:7801/mcp" }
  }
}`}
        </pre>
      </Card>

      <Card title={<span><HistoryOutlined /> 最近测试历史</span>} size="small">
        {history.length > 0 ? (
          history.map((h, i) => (
            <div key={i} style={{ fontSize: 12, fontFamily: 'ui-monospace, Consolas, monospace', padding: '4px 0', borderBottom: '1px solid #f0f0f0' }}>
              {h.time}　{h.kind} {h.name}　{h.connected ? '✅' : '❌'}　{h.latency_ms} ms
            </div>
          ))
        ) : <Empty description="暂无历史" />}
      </Card>
    </div>
  )
}
