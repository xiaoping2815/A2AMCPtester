import React, { useState, useEffect, useCallback, useRef } from 'react'
import { ConfigProvider, Layout, Tabs, Table, Button, Modal, Form, Input, InputNumber, Select, Switch, Card, Tag, Space, Typography, message, Empty, Divider, Alert } from 'antd'
import {
  PlusOutlined, DeleteOutlined, PlayCircleOutlined, ToolOutlined,
  ExportOutlined, ApiOutlined, ThunderboltOutlined, HistoryOutlined,
  SyncOutlined, FolderOpenOutlined, SettingOutlined,
} from '@ant-design/icons'
import zhCN from 'antd/locale/zh_CN'

const { Header, Content } = Layout
const { Title, Text, Paragraph } = Typography
const { TextArea } = Input

const Go = window.go?.main?.App || {}
const call = async (m, ...a) => { try { return await Go[m](...a) } catch(e) { return 'ERROR: ' + e } }

const isRecord = (v) => v !== null && typeof v === 'object' && !Array.isArray(v)

// 生成前端临时唯一 ID；后端 SaveConfig 也会为缺失/重复 ID 兜底迁移
const genConfigId = (prefix = 'cfg') => {
  try {
    if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
      return `${prefix}-${crypto.randomUUID()}`
    }
  } catch { /* 回退到时间戳 + 随机数 */ }
  return `${prefix}-${Date.now()}-${Math.random().toString(36).slice(2)}`
}

// temperature：留空用默认 0.7；显式 0 保留 0；非法返回 NaN
const parseTemperatureValue = (raw) => {
  const s = raw === undefined || raw === null ? '' : String(raw).trim()
  if (s === '') return 0.7
  if (!/^[+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?$/.test(s)) return NaN
  const n = Number(s)
  if (!Number.isFinite(n) || n < 0 || n > 2) return NaN
  return n
}

// max_tokens：留空/0 为 0；必须是非负整数（Go 侧字段为 uint32）；非法返回 NaN
const parseMaxTokensValue = (raw) => {
  const s = raw === undefined || raw === null ? '' : String(raw).trim()
  if (s === '') return 0
  if (!/^\d+$/.test(s)) return NaN
  const n = Number(s)
  if (!Number.isSafeInteger(n) || n > 0xffffffff) return NaN
  return n
}

const temperatureRule = {
  validator: (_, value) => {
    const s = value === undefined || value === null ? '' : String(value).trim()
    if (s === '') return Promise.resolve()
    if (Number.isNaN(parseTemperatureValue(s))) return Promise.reject(new Error('temperature 需为 0~2 的数字，留空默认 0.7'))
    return Promise.resolve()
  },
}

const maxTokensRule = {
  validator: (_, value) => {
    const s = value === undefined || value === null ? '' : String(value).trim()
    if (s === '') return Promise.resolve()
    if (Number.isNaN(parseMaxTokensValue(s))) return Promise.reject(new Error('max_tokens 需为不小于 0 的整数（0 或留空表示不传）'))
    return Promise.resolve()
  },
}

const formatChatTime = (s) => {
  if (!s) return ''
  const d = new Date(s)
  return Number.isNaN(d.getTime()) ? String(s) : d.toLocaleString()
}

// 后端持久化会话使用 snake_case；转换为页面内部使用的 turn 结构
const mapStoredTurn = (t) => ({
  id: t.id || genConfigId('turn'),
  time: t.time || '',
  prompt: t.prompt || '',
  modelId: t.model_id || '',
  agentId: t.agent_id || '',
  modelLabel: t.model_label || '',
  agentLabel: t.agent_label || '',
  success: !!t.success,
  canceled: !!t.canceled,
  error: t.error || '',
  stage: t.stage || '',
  llm: isRecord(t.llm) ? t.llm : {},
  a2a: isRecord(t.a2a) ? t.a2a : {},
  totalLatencyMs: Number(t.total_latency_ms) || 0,
})

// Go 后端 JSON 字段为 snake_case；AuthConfig 无 Label() 方法，需前端自行计算
const authLabel = (a) => {
  if (!a) return '无'
  if (a.type === 'bearer') return a.token ? 'Bearer' : 'Bearer(空)'
  if (a.type === 'oauth') return a.oauth?.access_token ? 'OAuth ✓' : 'OAuth(未授权)'
  return '无'
}

// 期望校验四态（通过 / 警告 / 失败 / 未验证）；无判定时回退到旧的“✅/❌”文本推断
const renderVerdictTag = (verdict, text) => {
  const meta = {
    pass: { color: 'success', label: '✅ 通过' },
    warn: { color: 'warning', label: '⚠️ 警告' },
    fail: { color: 'error', label: '❌ 失败' },
    unverified: { color: 'default', label: '○ 未验证' },
  }[verdict]
  if (meta) return <Tag color={meta.color}>{meta.label}</Tag>
  if (text?.includes('✅')) return <Tag color="success">成功</Tag>
  if (text?.includes('❌')) return <Tag color="error">失败</Tag>
  return <Tag>未测</Tag>
}

const splitTags = (list) => (Array.isArray(list) ? list.map(x => String(x).trim()).filter(Boolean) : [])

const mcpExpectToForm = (exp) => ({
  protocol_version: exp?.protocol_version || '',
  required_tools: splitTags(exp?.required_tools),
  forbidden_tools: splitTags(exp?.forbidden_tools),
  min_tools: Number(exp?.min_tools) || 0,
  required_resources: splitTags(exp?.required_resources),
  required_prompts: splitTags(exp?.required_prompts),
  max_latency_ms: Number(exp?.max_latency_ms) || 0,
})

const formToMcpExpect = (v) => ({
  protocol_version: (v.protocol_version || '').trim(),
  required_tools: splitTags(v.required_tools),
  forbidden_tools: splitTags(v.forbidden_tools),
  min_tools: Number(v.min_tools) || 0,
  required_resources: splitTags(v.required_resources),
  required_prompts: splitTags(v.required_prompts),
  max_latency_ms: Number(v.max_latency_ms) || 0,
})

const a2aExpectToForm = (exp) => ({
  protocol_version: exp?.protocol_version || '',
  required_skills: splitTags(exp?.required_skills),
  require_streaming: !!exp?.require_streaming,
  require_message: !!exp?.require_message,
  response_contains: exp?.response_contains || '',
  max_latency_ms: Number(exp?.max_latency_ms) || 0,
})

const formToA2aExpect = (v) => ({
  protocol_version: (v.protocol_version || '').trim(),
  required_skills: splitTags(v.required_skills),
  require_streaming: !!v.require_streaming,
  require_message: !!v.require_message,
  response_contains: (v.response_contains || '').trim(),
  max_latency_ms: Number(v.max_latency_ms) || 0,
})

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
  const [configError, setConfigError] = useState('')
  const [activeTab, setActiveTab] = useState('mcp')
  const [exporting, setExporting] = useState(false)
  const [checkingUpdate, setCheckingUpdate] = useState(false)

  const refresh = useCallback(async () => {
    setConfigError('')
    const cfg = await call('GetConfig')
    // 失败时 call() 返回 'ERROR: ...'，不能把它当配置对象渲染
    if (!isRecord(cfg)) {
      const detail = typeof cfg === 'string' && cfg.trim() ? cfg : '后端返回了无效的配置数据'
      setConfigError(detail)
      return detail
    }
    // 新后端会以空配置外壳 + GetConfigError 报告配置加载失败；旧后端没有该绑定则跳过
    if (typeof Go.GetConfigError === 'function') {
      const loadErr = await call('GetConfigError')
      if (typeof loadErr === 'string' && loadErr.trim() && !loadErr.startsWith('ERROR:')) {
        setConfigError(loadErr)
        return loadErr
      }
    }
    setConfig(cfg)
    const p = await call('GetConfigPath')
    setConfigPath(typeof p === 'string' && !p.startsWith('ERROR:') ? p : '')
    return ''
  }, [])

  useEffect(() => { refresh() }, [refresh])

  const handleSave = async (newCfg) => {
    const err = await call('SaveConfig', newCfg)
    if (err) {
      const text = typeof err === 'string' ? err : String(err)
      message.error(text)
      return text
    }
    message.success('已保存')
    const refreshErr = await refresh()
    if (refreshErr) message.warning('已保存，但刷新配置失败：' + refreshErr)
    return ''
  }

  if (!config) {
    return (
      <ConfigProvider locale={zhCN} theme={{ token: { colorPrimary: '#3b82f6', borderRadius: 8 } }}>
        <div style={{ padding: 40, textAlign: 'center' }}>
          {configError ? (
            <Alert
              type="error"
              showIcon
              message="加载配置失败"
              description={
                <div>
                  <div>{configError}</div>
                  <Button type="primary" style={{ marginTop: 12 }} onClick={() => refresh()}>重试</Button>
                </div>
              }
            />
          ) : '加载中…'}
        </div>
      </ConfigProvider>
    )
  }

  const exportReport = async () => {
    if (exporting) return
    setExporting(true)
    try {
      const result = await call('ExportReport', activeTab === 'service' ? 'all' : activeTab === 'a2a' ? 'A2A' : activeTab === 'openai' ? 'OpenAI' : 'MCP')
      message.info(result)
    } finally {
      setExporting(false)
    }
  }

  const checkUpdate = async () => {
    if (checkingUpdate) return
    setCheckingUpdate(true)
    try {
      const msg = await call('CheckUpdate')
      if (typeof msg !== 'string') { message.error('检查更新失败：返回结果异常'); return }
      if (/失败|ERROR/i.test(msg)) { message.error(msg); return }
      if (!msg.trim()) { message.error('检查更新失败：后端未返回结果'); return }
      if (msg.includes('发现新版本')) {
        Modal.confirm({
          title: '发现新版本',
          content: msg + '，是否立即下载更新？',
          okText: '更新',
          cancelText: '取消',
          onOk: async () => {
            const hide = message.loading('正在下载更新…', 0)
            let result
            try {
              result = await call('DownloadUpdate')
            } finally {
              hide()
            }
            const text = typeof result === 'string' ? result : String(result ?? '')
            if (!text.trim() || /失败|不支持|ERROR/i.test(text)) message.error(text || '下载更新失败')
            else message.info(text)
          },
        })
      } else if (msg.includes('已是最新版本')) {
        message.success(msg)
      } else {
        message.warning(msg)
      }
    } finally {
      setCheckingUpdate(false)
    }
  }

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
          <img src="/icon.png" alt="A2AMCP" style={{ width: 34, height: 34, borderRadius: 8, flexShrink: 0, boxShadow: '0 1px 3px rgba(29,78,216,.25)' }} />
          <Title level={4} style={{ margin: 0, whiteSpace: 'nowrap', flexShrink: 0 }} title={configPath}>A2A / MCP 协议测试工具</Title>
          <Tag color="success" style={{ flexShrink: 0, margin: 0 }}>{config.profile || 'stable'}</Tag>
        </Header>
        <Content style={{ padding: 16, overflow: 'auto', background: '#f8f9fb' }}>
          {configError && (
            <Alert
              type="error"
              showIcon
              message="配置刷新失败"
              description={configError}
              action={<Button size="small" onClick={() => refresh()}>重试</Button>}
              style={{ marginBottom: 12 }}
            />
          )}
          <div style={{ display: 'block', marginBottom: 8 }}>
            {activeTab !== 'connector' && (
              <button
                type="button"
                disabled={exporting}
                style={{ padding: '4px 12px', borderRadius: 6, border: '1px solid #3b82f6', background: '#3b82f6', color: '#fff', cursor: exporting ? 'not-allowed' : 'pointer', opacity: exporting ? 0.65 : 1, marginRight: 8 }}
                onClick={exportReport}
              >{exporting ? '导出中…' : '导出 HTML'}</button>
            )}
            <button
              type="button"
              disabled={checkingUpdate}
              style={{ padding: '4px 12px', borderRadius: 6, border: '1px solid #3b82f6', background: '#fff', color: '#3b82f6', cursor: checkingUpdate ? 'not-allowed' : 'pointer', opacity: checkingUpdate ? 0.65 : 1 }}
              onClick={checkUpdate}
            >{checkingUpdate ? '检查中…' : '检查更新'}</button>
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
  const [toolTargetId, setToolTargetId] = useState(null)
  const [toolForm] = Form.useForm()
  const [modalOpen, setModalOpen] = useState(false)
  const [form] = Form.useForm()
  const [saving, setSaving] = useState(false)
  const [deletingId, setDeletingId] = useState(null)
  const deletingRef = useRef(null)
  const [testingId, setTestingId] = useState(null)
  const testingRef = useRef(null)
  const [verdicts, setVerdicts] = useState({})
  const [expectOpen, setExpectOpen] = useState(false)
  const [expectIndex, setExpectIndex] = useState(-1)
  const [expectSaving, setExpectSaving] = useState(false)
  const [expectForm] = Form.useForm()
  // OAuth 授权弹窗状态
  const [oauthOpen, setOauthOpen] = useState(false)
  const [oauthInfo, setOauthInfo] = useState({ state: 'idle', authURL: '', redirect: '', progress: '' })
  const [oauthRun, setOauthRun] = useState(0)
  const oauthSessionRef = useRef(0)
  const oauthFinishedRef = useRef(false)
  const oauthTimerRef = useRef(null)

  const serverList = Array.isArray(config.mcp_servers) ? config.mcp_servers : []

  const loadResults = useCallback(async () => {
    const list = Array.isArray(config.mcp_servers) ? config.mcp_servers : []
    const r = {}
    const v = {}
    for (const s of list) { r[s.id] = await call('GetResult', s.id) }
    for (const s of list) { v[s.id] = await call('GetVerdict', s.id) }
    setResults(r)
    setVerdicts(v)
    const o = {}
    for (let i = 0; i < list.length; i++) {
      o[list[i].id] = await call('GetOAuthStatus', i)
    }
    setOauthStates(o)
  }, [config])

  useEffect(() => { loadResults() }, [loadResults])

  // 轮询闭包始终调用最新的 loadResults / onRefresh，避免旧 config 快照
  const loadResultsRef = useRef(loadResults)
  const onRefreshRef = useRef(onRefresh)
  useEffect(() => {
    loadResultsRef.current = loadResults
    onRefreshRef.current = onRefresh
  }, [loadResults, onRefresh])

  // 授权弹窗打开时轮询后端状态；done 后停止轮询，并且每个授权会话只刷新一次
  useEffect(() => {
    if (!oauthOpen || oauthFinishedRef.current) return undefined
    const session = oauthSessionRef.current
    let alive = true
    let stopped = false
    let inFlight = false
    const stopPolling = () => {
      stopped = true
      if (oauthTimerRef.current) {
        clearInterval(oauthTimerRef.current)
        oauthTimerRef.current = null
      }
    }
    const refreshAfterOAuth = async () => {
      try { await loadResultsRef.current?.() } catch { /* 结果刷新失败不阻塞配置刷新 */ }
      try { await onRefreshRef.current?.() } catch { /* 顶层配置刷新失败由 App 显示错误 */ }
    }
    const tick = async () => {
      if (!alive || stopped || inFlight || oauthFinishedRef.current || oauthSessionRef.current !== session) return
      inFlight = true
      let raw
      try {
        raw = await call('GetOAuthPending')
      } finally {
        inFlight = false
      }
      // await 返回后再次检查：弹窗已关闭、流程已失败或已开启新会话时不再 setState
      if (!alive || stopped || oauthFinishedRef.current || oauthSessionRef.current !== session) return
      if (typeof raw !== 'string' || !raw.includes('\x01')) return
      const [state, authURL = '', redirect = '', ...rest] = raw.split('\x01')
      const progress = rest.join('\x01')
      if (state === 'done') {
        stopPolling()
        alive = false
        oauthFinishedRef.current = true
        setOauthInfo({ state, authURL, redirect, progress })
        // 后端已保存新凭据：刷新测试结果和顶层 config（旧 config 快照不能回写覆盖）
        refreshAfterOAuth()
        return
      }
      // 忽略空的 idle，保留「正在启动授权流程…」；其余进度照常展示
      if (state === 'pending' || progress) {
        setOauthInfo({ state, authURL, redirect, progress })
      }
    }
    oauthTimerRef.current = setInterval(tick, 1500)
    tick()
    return () => {
      alive = false
      stopped = true
      if (oauthTimerRef.current) {
        clearInterval(oauthTimerRef.current)
        oauthTimerRef.current = null
      }
    }
  }, [oauthOpen, oauthRun])

  const test = async (i, id) => {
    if (testingRef.current !== null || deletingRef.current !== null) return
    testingRef.current = id
    setTestingId(id)
    try {
      const msg = await call('TestMCP', i)
      if (msg?.startsWith('⚠')) { message.warning(msg); return }
      if (msg) { message.error(msg); return }
      const verdict = await call('GetVerdict', id)
      if (verdict === 'fail') message.error('测试完成，但期望校验未通过')
      else if (verdict === 'warn') message.warning('测试完成，期望校验有警告')
      else if (verdict === 'unverified') message.info('测试完成（未配置期望，判定为未验证）')
      else message.success('测试完成，期望校验通过')
      await loadResults()
    } finally {
      testingRef.current = null
      setTestingId(null)
    }
  }

  const releaseDeleteLock = () => {
    deletingRef.current = null
    setDeletingId(null)
  }

  const del = (r, i) => {
    if (deletingRef.current !== null || testingRef.current !== null) return
    const id = r.id
    let submitting = false
    deletingRef.current = id
    setDeletingId(id)
    Modal.confirm({
      title: '确认删除 MCP Server',
      content: `确定要删除「${r.name || r.url || id}」吗？删除后不可恢复。`,
      okText: '删除',
      cancelText: '取消',
      okButtonProps: { danger: true },
      onCancel: () => { if (!submitting) releaseDeleteLock() },
      onOk: async () => {
        if (submitting) return
        submitting = true
        try {
          const err = await call('DeleteMCPServer', i)
          if (err) {
            message.error(typeof err === 'string' ? err : String(err))
            return
          }
          message.success('已删除')
          setToolTargetId(prev => (prev === id ? null : prev))
          const refreshErr = await onRefreshRef.current?.()
          if (refreshErr) message.warning('已删除，但刷新配置失败：' + refreshErr)
        } finally {
          releaseDeleteLock()
        }
      },
    })
  }

  const startOAuth = async (i) => {
    if (deletingRef.current !== null || testingRef.current !== null) return
    const session = oauthSessionRef.current + 1
    oauthSessionRef.current = session
    oauthFinishedRef.current = false
    if (oauthTimerRef.current) {
      clearInterval(oauthTimerRef.current)
      oauthTimerRef.current = null
    }
    setOauthRun(session)
    setOauthInfo({ state: 'pending', authURL: '', redirect: '', progress: '正在启动授权流程…' })
    setOauthOpen(true)
    const msg = await call('StartOAuthAsync', i, 300)
    // 弹窗已关闭或已发起新的授权流程：忽略过期回调
    if (oauthSessionRef.current !== session) return
    if (msg === '授权流程已启动') return
    // 启动失败：立即结束轮询并把弹窗从「准备中」切到明确的错误态
    const text = typeof msg === 'string' && msg.trim() ? msg : '授权流程启动失败'
    oauthFinishedRef.current = true
    if (oauthTimerRef.current) {
      clearInterval(oauthTimerRef.current)
      oauthTimerRef.current = null
    }
    setOauthInfo({ state: 'done', authURL: '', redirect: '', progress: text.startsWith('❌') ? text : `❌ ${text}` })
    message.warning(text)
  }

  const closeOAuth = async () => {
    // 使在途的启动回调/轮询结果失效，并立即停表
    oauthSessionRef.current += 1
    if (oauthTimerRef.current) {
      clearInterval(oauthTimerRef.current)
      oauthTimerRef.current = null
    }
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
    if (deletingRef.current !== null || testingRef.current !== null) return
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
    if (saving) return
    let v
    try { v = await form.validateFields() } catch { return }
    const name = v.url ? v.url.replace(/^https?:\/\//, '').replace(/\/.*$/, '') : 'server'
    const obj = {
      id: '', name, url: v.url,
      auth: { type: v.auth || 'none', token: v.token || '' },
      protocol_version: v.ver || 'auto',
    }
    setSaving(true)
    try {
      const err = await call('AddMCPServer', obj)
      if (err) { message.error(typeof err === 'string' ? err : String(err)); return }
      message.success('已添加')
      setModalOpen(false)
      const refreshErr = await onRefreshRef.current?.()
      if (refreshErr) message.warning('已添加，但刷新配置失败：' + refreshErr)
    } finally {
      setSaving(false)
    }
  }

  const runTool = async () => {
    // 目标 ID 稳定；执行时在当前列表重新定位下标，目标已被删除则不调用后端
    const idx = toolTargetId === null ? -1 : serverList.findIndex(s => s.id === toolTargetId)
    if (idx < 0) {
      message.warning('原试调用目标已不存在（可能已被删除），请重新选择目标')
      return
    }
    const v = await toolForm.validateFields()
    const r = await call('CallTool', idx, v.tool, v.args || '{}')
    Modal.info({ title: '调用结果', content: <pre style={{ whiteSpace: 'pre-wrap', fontSize: 12 }}>{r}</pre>, width: 600 })
  }

  const openExpect = (r, i) => {
    if (busy) return
    setExpectIndex(i)
    expectForm.setFieldsValue(mcpExpectToForm(r.expect))
    setExpectOpen(true)
  }

  const closeExpect = () => {
    if (expectSaving) return
    setExpectOpen(false)
    setExpectIndex(-1)
  }

  const refreshAfterExpect = async () => {
    try { await onRefreshRef.current?.() } catch { /* 刷新失败不阻塞 */ }
    await loadResultsRef.current?.()
  }

  const saveExpect = async () => {
    if (expectSaving || expectIndex < 0) return
    let v
    try { v = await expectForm.validateFields() } catch { return }
    setExpectSaving(true)
    try {
      const err = await call('SetMCPExpectation', expectIndex, formToMcpExpect(v))
      if (err) { message.error(typeof err === 'string' ? err : String(err)); return }
      message.success('期望已保存，旧结果已清除，请重新测试')
      setExpectOpen(false)
      setExpectIndex(-1)
      await refreshAfterExpect()
    } finally { setExpectSaving(false) }
  }

  const clearExpect = async () => {
    if (expectSaving || expectIndex < 0) return
    setExpectSaving(true)
    try {
      const err = await call('SetMCPExpectation', expectIndex, {})
      if (err) { message.error(typeof err === 'string' ? err : String(err)); return }
      message.success('已清除期望，判定将回到未验证')
      setExpectOpen(false)
      setExpectIndex(-1)
      await refreshAfterExpect()
    } finally { setExpectSaving(false) }
  }

  const toolTargetIndex = toolTargetId === null ? -1 : serverList.findIndex(s => s.id === toolTargetId)
  const toolTarget = toolTargetIndex >= 0 ? serverList[toolTargetIndex] : null
  const busy = deletingId !== null || testingId !== null || expectSaving

  const columns = [
    { title: '期望判定', dataIndex: 'status', width: 100, render: (_, r) => renderVerdictTag(verdicts[r.id] || '', results[r.id] || '') },
    { title: '期望', dataIndex: 'expect', width: 64, render: (_, r) => r.expect ? <Tag color="blue">已配置</Tag> : <Tag>未配置</Tag> },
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
    { title: '操作', width: 340, render: (_, r, i) => (
      <Space size="small" wrap>
        <Button type="primary" size="small" icon={<PlayCircleOutlined />} loading={testingId === r.id} disabled={busy && testingId !== r.id} onClick={() => test(i, r.id)}>测试</Button>
        {r.auth?.type === 'oauth' && (
          <Button size="small" disabled={busy} onClick={() => startOAuth(i)}>授权</Button>
        )}
        {r.auth?.type === 'oauth' && oauthStates[r.id]?.includes('过期') && (
          <Button size="small" disabled={busy} onClick={() => refreshToken(i)}>刷新</Button>
        )}
        <Button size="small" icon={<ToolOutlined />} disabled={busy} onClick={() => setToolTargetId(r.id)}>调用</Button>
        <Button size="small" icon={<SettingOutlined />} disabled={busy} onClick={() => openExpect(r, i)}>期望</Button>
        <Button size="small" danger icon={<DeleteOutlined />} loading={deletingId === r.id} disabled={busy && deletingId !== r.id} onClick={() => del(r, i)} />
      </Space>
    )},
  ]

  return (
    <div>
      <Space style={{ marginBottom: 16 }}>
        <Button type="primary" icon={<PlusOutlined />} disabled={busy || saving} onClick={() => { form.resetFields(); setModalOpen(true) }}>添加 Server</Button>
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

      {toolTargetId !== null && (
        toolTarget ? (
          <Card title={`试调用工具（目标: ${toolTarget.name}）`} size="small" style={{ marginBottom: 16 }}
            extra={<Button size="small" onClick={() => setToolTargetId(null)}>收起</Button>}>
            <Form form={toolForm} layout="inline" onFinish={runTool}>
              <Form.Item name="tool" label="工具名" rules={[{ required: true }]}><Input placeholder="echo" /></Form.Item>
              <Form.Item name="args" label="参数 JSON"><TextArea rows={2} placeholder="{}" style={{ width: 300 }} /></Form.Item>
              <Form.Item><Button type="primary" htmlType="submit" icon={<ThunderboltOutlined />} disabled={busy}>执行调用</Button></Form.Item>
            </Form>
          </Card>
        ) : (
          <Alert
            type="warning"
            showIcon
            message="原试调用目标已不存在（可能已被删除），请重新选择目标"
            action={<Button size="small" onClick={() => setToolTargetId(null)}>收起</Button>}
            style={{ marginBottom: 16 }}
          />
        )
      )}

      <Card title="测试结果" size="small">
        {serverList.filter(s => results[s.id]).map(s => (
          <pre key={s.id} style={{ background: '#fafbfc', border: '1px solid #eef1f6', borderRadius: 6, padding: 12, fontSize: 12, fontFamily: 'ui-monospace, Consolas, monospace', marginBottom: 8, maxHeight: 300, overflow: 'auto' }}>
            {results[s.id]}
          </pre>
        ))}
        {!serverList.some(s => results[s.id]) && <Empty description="暂无结果，点击测试运行" />}
      </Card>

      <Modal title="新增 MCP Server" open={modalOpen} onOk={save} onCancel={() => { if (!saving) setModalOpen(false) }} width={540} okText="添加" cancelText="取消" confirmLoading={saving}>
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

      <Modal title={`设置期望校验（${serverList[expectIndex]?.name || ''}）`} open={expectOpen} onCancel={closeExpect} width={620}
        footer={<Space style={{ display: 'flex', justifyContent: 'space-between', width: '100%' }}>
          <Button danger onClick={clearExpect} loading={expectSaving}>清除期望</Button>
          <Space><Button onClick={closeExpect} disabled={expectSaving}>取消</Button><Button type="primary" onClick={saveExpect} loading={expectSaving}>保存期望</Button></Space>
        </Space>}>
        <Form form={expectForm} layout="vertical">
          <Alert type="info" showIcon style={{ marginBottom: 12 }} message="保存期望不会自动测试；保存后该目标旧结果会被清除，请重新点击「测试」得到新判定。留空/0 表示不校验该项。" />
          <Form.Item name="protocol_version" label="期望协商协议版本（可选）"><Input placeholder="例如 2025-11-25" /></Form.Item>
          <Form.Item name="required_tools" label="必需工具（回车或逗号分隔；全部必须存在）"><Select mode="tags" tokenSeparators={[',', '，']} placeholder="例如 echo" /></Form.Item>
          <Form.Item name="forbidden_tools" label="禁止工具（出现任意一个即失败）"><Select mode="tags" tokenSeparators={[',', '，']} placeholder="例如 rm, exec" /></Form.Item>
          <Form.Item name="required_resources" label="必需资源（URI 或名称，全部必须存在）"><Select mode="tags" tokenSeparators={[',', '，']} /></Form.Item>
          <Form.Item name="required_prompts" label="必需提示模板名称（全部必须存在）"><Select mode="tags" tokenSeparators={[',', '，']} /></Form.Item>
          <Space size="large" wrap>
            <Form.Item name="min_tools" label="工具数量下限"><InputNumber min={0} precision={0} style={{ width: 140 }} /></Form.Item>
            <Form.Item name="max_latency_ms" label="最大耗时 ms（超出仅警告）"><InputNumber min={0} precision={0} style={{ width: 180 }} /></Form.Item>
          </Space>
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
  const [saving, setSaving] = useState(false)
  const [deletingId, setDeletingId] = useState(null)
  const deletingRef = useRef(null)
  const [testingId, setTestingId] = useState(null)
  const testingRef = useRef(null)
  const [verdicts, setVerdicts] = useState({})
  const [expectOpen, setExpectOpen] = useState(false)
  const [expectIndex, setExpectIndex] = useState(-1)
  const [expectSaving, setExpectSaving] = useState(false)
  const [expectForm] = Form.useForm()

  const agentList = Array.isArray(config.a2a_agents) ? config.a2a_agents : []

  const loadResults = useCallback(async () => {
    const list = Array.isArray(config.a2a_agents) ? config.a2a_agents : []
    const r = {}
    const v = {}
    for (const a of list) { r[a.id] = await call('GetResult', a.id) }
    for (const a of list) { v[a.id] = await call('GetVerdict', a.id) }
    setResults(r)
    setVerdicts(v)
  }, [config])

  useEffect(() => { loadResults() }, [loadResults])

  const onRefreshRef = useRef(onRefresh)
  useEffect(() => { onRefreshRef.current = onRefresh }, [onRefresh])

  const test = async (i, id) => {
    if (testingRef.current !== null || deletingRef.current !== null) return
    testingRef.current = id
    setTestingId(id)
    try {
      const msg = await call('TestA2A', i)
      if (msg?.startsWith('⚠')) { message.warning(msg); return }
      if (msg) { message.error(msg); return }
      const verdict = await call('GetVerdict', id)
      if (verdict === 'fail') message.error('测试完成，但期望校验未通过')
      else if (verdict === 'warn') message.warning('测试完成，期望校验有警告')
      else if (verdict === 'unverified') message.info('测试完成（未配置期望，判定为未验证）')
      else message.success('测试完成，期望校验通过')
      await loadResults()
    } finally {
      testingRef.current = null
      setTestingId(null)
    }
  }

  const releaseDeleteLock = () => {
    deletingRef.current = null
    setDeletingId(null)
  }

  const del = (r, i) => {
    if (deletingRef.current !== null || testingRef.current !== null) return
    const id = r.id
    let submitting = false
    deletingRef.current = id
    setDeletingId(id)
    Modal.confirm({
      title: '确认删除 A2A Agent',
      content: `确定要删除「${r.name || r.url || id}」吗？删除后不可恢复。`,
      okText: '删除',
      cancelText: '取消',
      okButtonProps: { danger: true },
      onCancel: () => { if (!submitting) releaseDeleteLock() },
      onOk: async () => {
        if (submitting) return
        submitting = true
        try {
          const err = await call('DeleteA2AAgent', i)
          if (err) {
            message.error(typeof err === 'string' ? err : String(err))
            return
          }
          message.success('已删除')
          const refreshErr = await onRefreshRef.current?.()
          if (refreshErr) message.warning('已删除，但刷新配置失败：' + refreshErr)
        } finally {
          releaseDeleteLock()
        }
      },
    })
  }

  const save = async () => {
    if (saving) return
    let v
    try { v = await form.validateFields() } catch { return }
    const name = v.url ? v.url.replace(/^https?:\/\//, '').replace(/\/.*$/, '') : 'agent'
    const obj = {
      id: '', name, url: v.url,
      auth: { type: v.auth || 'none', token: v.token || '' },
    }
    setSaving(true)
    try {
      const err = await call('AddA2AAgent', obj)
      if (err) {
        message.error(typeof err === 'string' ? err : String(err))
        return
      }
      message.success('已添加')
      setModalOpen(false)
      const refreshErr = await onRefreshRef.current?.()
      if (refreshErr) message.warning('已添加，但刷新配置失败：' + refreshErr)
    } finally {
      setSaving(false)
    }
  }

  const openExpect = (r, i) => {
    if (busy) return
    setExpectIndex(i)
    expectForm.setFieldsValue(a2aExpectToForm(r.expect))
    setExpectOpen(true)
  }

  const closeExpect = () => {
    if (expectSaving) return
    setExpectOpen(false)
    setExpectIndex(-1)
  }

  const refreshAfterExpect = async () => {
    try { await onRefreshRef.current?.() } catch { /* 刷新失败不阻塞 */ }
    await loadResults()
  }

  const saveExpect = async () => {
    if (expectSaving || expectIndex < 0) return
    let v
    try { v = await expectForm.validateFields() } catch { return }
    setExpectSaving(true)
    try {
      const err = await call('SetA2AExpectation', expectIndex, formToA2aExpect(v))
      if (err) { message.error(typeof err === 'string' ? err : String(err)); return }
      message.success('期望已保存，旧结果已清除，请重新测试')
      setExpectOpen(false)
      setExpectIndex(-1)
      await refreshAfterExpect()
    } finally { setExpectSaving(false) }
  }

  const clearExpect = async () => {
    if (expectSaving || expectIndex < 0) return
    setExpectSaving(true)
    try {
      const err = await call('SetA2AExpectation', expectIndex, {})
      if (err) { message.error(typeof err === 'string' ? err : String(err)); return }
      message.success('已清除期望，判定将回到未验证')
      setExpectOpen(false)
      setExpectIndex(-1)
      await refreshAfterExpect()
    } finally { setExpectSaving(false) }
  }

  const busy = deletingId !== null || testingId !== null || expectSaving

  const columns = [
    { title: '期望判定', dataIndex: 'status', width: 104, render: (_, r) => renderVerdictTag(verdicts[r.id] || '', results[r.id] || '') },
    { title: '期望', dataIndex: 'expect', width: 70, render: (_, r) => r.expect ? <Tag color="blue">已配置</Tag> : <Tag>未配置</Tag> },
    { title: '名称', dataIndex: 'name', width: 140, ellipsis: true },
    { title: 'URL', dataIndex: 'url', ellipsis: true },
    { title: '鉴权', dataIndex: 'auth', width: 80, render: a => authLabel(a) },
    { title: '操作', width: 185, render: (_, r, i) => (
      <Space size="small">
        <Button type="primary" size="small" icon={<PlayCircleOutlined />} loading={testingId === r.id} disabled={busy && testingId !== r.id} onClick={() => test(i, r.id)}>测试</Button>
        <Button size="small" icon={<SettingOutlined />} disabled={busy} onClick={() => openExpect(r, i)}>期望</Button>
        <Button size="small" danger icon={<DeleteOutlined />} loading={deletingId === r.id} disabled={busy && deletingId !== r.id} onClick={() => del(r, i)} />
      </Space>
    )},
  ]

  return (
    <div>
      <Space style={{ marginBottom: 16 }}>
        <Button type="primary" icon={<PlusOutlined />} disabled={busy || saving} onClick={() => { form.resetFields(); setModalOpen(true) }}>添加 Agent</Button>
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

      <Modal title="新增 A2A Agent" open={modalOpen} onOk={save} onCancel={() => { if (!saving) setModalOpen(false) }} width={500} okText="添加" cancelText="取消" confirmLoading={saving}>
          <Form form={form} layout="vertical">
            <Form.Item name="url" label="URL" rules={[{ required: true, message: '请填写 URL' }]}>
              <Input placeholder="http://agent-host" />
            </Form.Item>
            <Form.Item name="auth" label="鉴权" initialValue="none"><Select options={[{value:'none',label:'无鉴权'},{value:'bearer',label:'Bearer'}]} /></Form.Item>
            <Form.Item name="token" label="Token（支持 env:）"><Input placeholder="env:TOKEN" /></Form.Item>
          </Form>
      </Modal>

      <Modal title={`设置期望校验（${agentList[expectIndex]?.name || ''}）`} open={expectOpen} onCancel={closeExpect} width={600}
        footer={<Space style={{ display: 'flex', justifyContent: 'space-between', width: '100%' }}>
          <Button danger onClick={clearExpect} loading={expectSaving}>清除期望</Button>
          <Space><Button onClick={closeExpect} disabled={expectSaving}>取消</Button><Button type="primary" onClick={saveExpect} loading={expectSaving}>保存期望</Button></Space>
        </Space>}>
        <Form form={expectForm} layout="vertical">
          <Alert type="info" showIcon style={{ marginBottom: 12 }} message="保存后旧结果会被清除，请重新点击「测试」。耗时超限只产生「警告」；其余不满足为「失败」。" />
          <Form.Item name="protocol_version" label="期望协议版本（可选）"><Input placeholder="留空不校验" /></Form.Item>
          <Form.Item name="required_skills" label="必需技能（填空卡片 Skill ID 或名称，回车/逗号分隔）"><Select mode="tags" tokenSeparators={[',', '，']} placeholder="例如 echo" /></Form.Item>
          <Space size="large" wrap>
            <Form.Item name="require_streaming" label="要求流式测试通过" valuePropName="checked"><Switch /></Form.Item>
            <Form.Item name="require_message" label="要求 message/send 成功" valuePropName="checked"><Switch /></Form.Item>
          </Space>
          <Form.Item name="response_contains" label="响应文本必须包含（message/send）"><Input placeholder="例如 收到" /></Form.Item>
          <Form.Item name="max_latency_ms" label="最大耗时 ms（0/留空不校验；超出仅警告）"><InputNumber min={0} precision={0} style={{ width: 200 }} /></Form.Item>
        </Form>
      </Modal>
    </div>
  )
}

// ─── OpenAI 页 ─────────────────────────────────────────────────────────────

function OpenAIPage({ config, onSave }) {
  const [modalOpen, setModalOpen] = useState(false)
  const [form] = Form.useForm()
  const [saving, setSaving] = useState(false)
  const [deletingIdx, setDeletingIdx] = useState(null)
  const deletingRef = useRef(null)
  // “大模型 → A2A 对话”状态
  const [chatModelId, setChatModelId] = useState('')
  const [chatAgentId, setChatAgentId] = useState('')
  const [chatInput, setChatInput] = useState('')
  const [chatBusy, setChatBusy] = useState(false)
  const [chatTurns, setChatTurns] = useState([])
  const [chatError, setChatError] = useState('')
  const [conversations, setConversations] = useState([])
  const [activeConversationId, setActiveConversationId] = useState('')
  const [streamState, setStreamState] = useState(null)
  const chatBusyRef = useRef(false)
  const requestIdRef = useRef(null)

  const cfgList = Array.isArray(config.openai_configs) ? config.openai_configs : []
  const agentList = Array.isArray(config.a2a_agents) ? config.a2a_agents : []
  const selectedModel = cfgList.find(m => m.id === chatModelId) || null
  const selectedAgent = agentList.find(a => a.id === chatAgentId) || null

  // 配置增删后自动选中第一个可用项；当前选择仍存在则保持不变
  useEffect(() => {
    const models = Array.isArray(config.openai_configs) ? config.openai_configs : []
    const agents = Array.isArray(config.a2a_agents) ? config.a2a_agents : []
    setChatModelId(prev => (prev && models.some(m => m.id === prev) ? prev : (models[0]?.id || '')))
    setChatAgentId(prev => (prev && agents.some(a => a.id === prev) ? prev : (agents[0]?.id || '')))
  }, [config])

  const loadConversations = useCallback(async () => {
    const list = await call('ListConversations')
    setConversations(Array.isArray(list) ? list : [])
  }, [])

  useEffect(() => { loadConversations() }, [loadConversations])

  // 订阅 Wails 后端实时增量事件（window.runtime 由 Wails 注入；普通浏览器预览时安全跳过）
  useEffect(() => {
    const rt = typeof window !== 'undefined' ? window.runtime : null
    if (!rt || typeof rt.EventsOn !== 'function') return undefined
    const handler = (ev) => {
      if (!isRecord(ev) || !ev.requestId || ev.requestId !== requestIdRef.current) return
      setStreamState(prev => {
        if (!prev || prev.requestId !== ev.requestId) return prev
        return {
          ...prev,
          content: prev.content + (typeof ev.content === 'string' ? ev.content : ''),
          reasoning: prev.reasoning + (typeof ev.reasoning === 'string' ? ev.reasoning : ''),
        }
      })
    }
    rt.EventsOn('a2amcp:chat-delta', handler)
    return () => {
      try { if (typeof rt.EventsOff === 'function') rt.EventsOff('a2amcp:chat-delta') } catch { /* ignore */ }
    }
  }, [])

  const startNewConversation = () => {
    if (chatBusyRef.current) return
    setActiveConversationId('')
    setChatTurns([])
    setChatError('')
  }

  const openConversation = async (id) => {
    if (chatBusyRef.current || !id) return
    const c = await call('GetConversation', id)
    if (!isRecord(c)) {
      message.error(typeof c === 'string' && c.startsWith('ERROR:') ? c : '会话不存在或读取失败')
      loadConversations()
      return
    }
    setActiveConversationId(c.id || id)
    setChatTurns((Array.isArray(c.turns) ? c.turns : []).map(mapStoredTurn))
    if (c.model_id) setChatModelId(c.model_id)
    if (c.agent_id) setChatAgentId(c.agent_id)
    setChatError('')
  }

  const deleteActiveConversation = () => {
    if (chatBusyRef.current || !activeConversationId) return
    const id = activeConversationId
    const title = conversations.find(c => c.id === id)?.title || '当前对话'
    Modal.confirm({
      title: '删除历史会话',
      content: `确定永久删除会话「${title}」及其全部轮次吗？`,
      okText: '删除',
      cancelText: '取消',
      okButtonProps: { danger: true },
      onOk: async () => {
        const err = await call('DeleteConversation', id)
        if (typeof err === 'string' && err && !err.startsWith('ERROR:')) { message.error(err); return }
        if (typeof err === 'string' && err.startsWith('ERROR:')) { message.error(err); return }
        message.success('会话已删除')
        if (activeConversationId === id) {
          setActiveConversationId('')
          setChatTurns([])
          setChatError('')
        }
        await loadConversations()
      },
    })
  }

  const cancelChat = async () => {
    const id = requestIdRef.current
    if (!id) return
    const msg = await call('CancelChat', id)
    if (typeof msg === 'string' && msg.startsWith('ERROR:')) message.error(msg)
    else message.info(msg || '已请求取消')
  }

  const sendChat = async () => {
    if (chatBusyRef.current) return
    if (!selectedModel) { message.warning('请先在 OpenAI 页添加并选择模型配置'); return }
    if (!selectedAgent) { message.warning('请先在 A2A 页添加 Agent，再回来选择目标'); return }
    const prompt = chatInput.trim()
    if (!prompt) { message.warning('请输入要发送的内容'); return }
    const requestId = genConfigId('chat')
    const modelLabel = selectedModel.name || selectedModel.model || selectedModel.base_url || '模型'
    const agentLabel = selectedAgent.name || selectedAgent.url || 'A2A Agent'
    requestIdRef.current = requestId
    chatBusyRef.current = true
    setChatBusy(true)
    setChatError('')
    setStreamState({ requestId, prompt, modelLabel, agentLabel, content: '', reasoning: '' })
    try {
      // 多轮上下文由后端从持久化会话还原（包含用户输入、上轮大模型输出和 A2A Agent 回复）
      const res = await call('ChatWithA2AStream', requestId, activeConversationId || '', selectedModel.id, selectedAgent.id, prompt)
      if (!isRecord(res)) {
        const msg = typeof res === 'string' && res.startsWith('ERROR:') ? res : '后端返回结果异常'
        setChatError(msg)
        message.error(msg)
        return
      }
      // 输入阶段错误/会话保存失败不会写入会话文件：不要追加本地幽灵轮次。
      if (!res.persisted) {
        const msg = res.error || '对话失败（本轮未保存）'
        setChatError(msg)
        message.error(msg)
        return
      }
      const turn = {
        id: genConfigId('turn'),
        time: new Date().toISOString(),
        prompt,
        modelId: selectedModel.id,
        agentId: selectedAgent.id,
        modelLabel,
        agentLabel,
        success: !!res.success,
        canceled: !!res.canceled,
        error: res.error || '',
        stage: res.stage || '',
        llm: isRecord(res.llm) ? res.llm : {},
        a2a: isRecord(res.a2a) ? res.a2a : {},
        totalLatencyMs: Number(res.total_latency_ms) || 0,
      }
      setChatTurns(prev => [...prev, turn])
      if (typeof res.conversation_id === 'string' && res.conversation_id) setActiveConversationId(res.conversation_id)
      loadConversations()
      if (turn.success) {
        setChatInput('')
        message.success('已完成一轮大模型 → A2A 对话')
      } else if (turn.canceled) {
        message.warning('已取消本轮对话')
      } else {
        setChatError(turn.error || '对话失败')
        message.error(turn.error || '对话失败')
      }
    } catch (e) {
      const msg = '对话请求失败：' + (e?.message || e)
      setChatError(msg)
      message.error(msg)
    } finally {
      requestIdRef.current = null
      chatBusyRef.current = false
      setChatBusy(false)
      setStreamState(null)
    }
  }

  const save = async () => {
    if (saving) return
    let v
    try { v = await form.validateFields() } catch { return }
    const temperature = parseTemperatureValue(v.temp)
    if (Number.isNaN(temperature)) { message.error('temperature 非法：请输入 0~2 的数字，留空默认 0.7'); return }
    const maxTokens = parseMaxTokensValue(v.max)
    if (Number.isNaN(maxTokens)) { message.error('max_tokens 非法：请输入不小于 0 的整数（0 或留空为不传）'); return }
    const newCfg = JSON.parse(JSON.stringify(config))
    newCfg.openai_configs = Array.isArray(newCfg.openai_configs) ? newCfg.openai_configs : []
    const name = v.base ? v.base.replace(/^https?:\/\//, '').replace(/\/.*$/, '') : 'llm'
    newCfg.openai_configs.push({
      id: genConfigId('ai'), name, base_url: v.base, api_key: v.key || '', model: v.model || '',
      temperature, max_tokens: maxTokens, system_prompt: v.system || '',
    })
    setSaving(true)
    try {
      // handleSave 返回 '' 表示保存并刷新成功；返回错误文本时保持弹窗与表单内容
      const err = await onSave(newCfg)
      if (err) return
      setModalOpen(false)
      form.resetFields()
    } catch (e) {
      message.error('保存失败：' + (e?.message || e))
    } finally {
      setSaving(false)
    }
  }

  const del = (i) => {
    if (deletingRef.current !== null || saving) return
    const target = cfgList[i]
    if (!target) return
    let submitting = false
    deletingRef.current = i
    setDeletingIdx(i)
    Modal.confirm({
      title: '确认删除模型配置',
      content: `确定要删除模型配置「${target.name || target.model || target.base_url || ''}」吗？`,
      okText: '删除',
      cancelText: '取消',
      okButtonProps: { danger: true },
      onCancel: () => {
        if (submitting) return
        deletingRef.current = null
        setDeletingIdx(null)
      },
      onOk: async () => {
        if (submitting) return
        submitting = true
        try {
          const newCfg = JSON.parse(JSON.stringify(config))
          newCfg.openai_configs = Array.isArray(newCfg.openai_configs) ? newCfg.openai_configs : []
          newCfg.openai_configs.splice(i, 1)
          await onSave(newCfg)
        } catch (e) {
          message.error('删除失败：' + (e?.message || e))
        } finally {
          deletingRef.current = null
          setDeletingIdx(null)
        }
      },
    })
  }

  const columns = [
    { title: '名称', dataIndex: 'name', ellipsis: true },
    { title: '模型', dataIndex: 'model' },
    { title: 'Base URL', dataIndex: 'base_url', ellipsis: true },
    { title: '操作', width: 80, render: (_, r, i) => (
      <Button danger size="small" icon={<DeleteOutlined />} loading={deletingIdx === i} disabled={deletingIdx !== null && deletingIdx !== i} onClick={() => del(i)} />
    )},
  ]

  return (
    <div>
      <Space style={{ marginBottom: 16 }}>
        <Button type="primary" icon={<PlusOutlined />} disabled={deletingIdx !== null || saving} onClick={() => { form.resetFields(); setModalOpen(true) }}>添加模型</Button>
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
      <Card
        title="大模型 → A2A 对话"
        size="small"
        extra={<Button size="small" danger disabled={chatBusy || !activeConversationId} onClick={deleteActiveConversation}>删除当前会话</Button>}
      >
        <Alert
          type="info"
          showIcon
          style={{ marginBottom: 12 }}
          message="流程：你的输入 → OpenAI 兼容大模型流式生成回答 → 自动以 A2A message/send 转发给所选 Agent → 展示 Agent 回复"
          description="对话自动持久化到本地 reports/conversations/，支持多会话切换与删除；多轮上下文包含用户输入、上轮大模型输出和 A2A Agent 回复；生成过程可实时查看并取消。API Key 支持 env:变量名 / file:路径，日志、会话与结果不会包含密钥。"
        />
        <Space wrap align="center" style={{ marginBottom: 12 }}>
          <Text strong>历史会话</Text>
          <Select
            value={activeConversationId || undefined}
            onChange={openConversation}
            placeholder="新对话（首次发送后自动保存）"
            style={{ width: 360 }}
            disabled={chatBusy}
            options={conversations.map(c => ({
              value: c.id,
              label: `${c.title || '新对话'} · ${c.turn_count || 0} 轮${c.last_success === false ? ' · 最近失败' : ''}`,
            }))}
          />
          <Button size="small" icon={<PlusOutlined />} onClick={startNewConversation} disabled={chatBusy}>新建对话</Button>
          <Text type="secondary" style={{ fontSize: 12 }}>共 {conversations.length} 个历史会话</Text>
        </Space>
        <Space wrap align="center" style={{ marginBottom: 12 }}>
          <Text strong>模型配置</Text>
          <Select
            value={selectedModel ? selectedModel.id : undefined}
            onChange={setChatModelId}
            placeholder="请先添加模型配置"
            style={{ width: 280 }}
            disabled={chatBusy}
            options={cfgList.map(m => ({
              value: m.id,
              label: `${m.name || m.model || m.base_url || '模型'}${m.model && m.name !== m.model ? ' · ' + m.model : ''}`,
            }))}
          />
          <Text strong>A2A Agent</Text>
          <Select
            value={selectedAgent ? selectedAgent.id : undefined}
            onChange={setChatAgentId}
            placeholder="请先在 A2A 页添加 Agent"
            style={{ width: 300 }}
            disabled={chatBusy}
            options={agentList.map(a => ({ value: a.id, label: `${a.name || 'Agent'} · ${a.url}` }))}
          />
        </Space>
        {cfgList.length === 0 && (
          <Alert type="warning" showIcon style={{ marginBottom: 12 }} message="还没有大模型配置，请先点上方「添加模型」填写 Base URL、模型名和 API Key。" />
        )}
        {agentList.length === 0 && (
          <Alert type="warning" showIcon style={{ marginBottom: 12 }} message="还没有 A2A Agent，请先到「A2A」页添加一个可用的 Agent URL。" />
        )}
        {selectedModel && selectedModel.max_tokens > 0 && selectedModel.max_tokens < 256 && (
          <Alert
            type="warning"
            showIcon
            style={{ marginBottom: 12 }}
            message="当前 max_tokens 较小：若使用带推理过程的模型，可能全部消耗在 reasoning_tokens 而没有正文，建议增大或留空使用服务端默认值。"
          />
        )}
        {(chatTurns.length > 0 || streamState) && (
          <div style={{ maxHeight: 520, overflowY: 'auto', border: '1px solid #eef1f6', borderRadius: 8, padding: 12, marginBottom: 12, background: '#fafbfc' }}>
            {chatTurns.map(t => (
              <div key={t.id} style={{ marginBottom: 16 }}>
                <div style={{ display: 'flex', justifyContent: 'flex-end', marginBottom: 8 }}>
                  <div style={{ background: '#eff6ff', border: '1px solid #bfdbfe', borderRadius: 10, padding: '8px 12px', maxWidth: '88%' }}>
                    <Text type="secondary" style={{ fontSize: 12 }}>你 · {formatChatTime(t.time)} · {t.modelLabel} → {t.agentLabel}</Text>
                    <pre style={{ margin: '4px 0 0', whiteSpace: 'pre-wrap', wordBreak: 'break-word', fontFamily: 'inherit', fontSize: 13 }}>{t.prompt}</pre>
                  </div>
                </div>
                {t.llm?.success ? (
                  <div style={{ marginBottom: 8 }}>
                    <Space size="small" wrap>
                      <Tag color="processing">大模型生成</Tag>
                      <Text type="secondary" style={{ fontSize: 12 }}>
                        {t.llm.model || t.modelLabel} · {t.llm.latency_ms || 0} ms · tokens {t.llm.total_tokens || 0}
                        {t.llm.reasoning_tokens > 0 ? `（其中推理 ${t.llm.reasoning_tokens}）` : ''}
                        {t.llm.finish_reason ? ` · finish_reason=${t.llm.finish_reason}` : ''}
                      </Text>
                    </Space>
                    <pre style={{ margin: '6px 0 0', padding: 10, whiteSpace: 'pre-wrap', wordBreak: 'break-word', background: '#fff', border: '1px solid #e2e6ed', borderRadius: 8, fontSize: 13, fontFamily: 'ui-monospace, Consolas, monospace' }}>{t.llm.content}</pre>
                  </div>
                ) : t.canceled ? (
                  <div style={{ marginBottom: 8 }}>
                    <Alert type="warning" showIcon message="本轮已取消" description={t.error || '已取消'} />
                    {t.llm?.content && (
                      <pre style={{ margin: '6px 0 0', padding: 10, whiteSpace: 'pre-wrap', wordBreak: 'break-word', background: '#fffbeb', border: '1px solid #fde68a', borderRadius: 8, fontSize: 13, fontFamily: 'ui-monospace, Consolas, monospace' }}>{t.llm.content}</pre>
                    )}
                  </div>
                ) : (
                  <Alert type="error" showIcon style={{ marginBottom: 8 }} message="大模型调用失败" description={t.llm?.error || t.error || '未知错误'} />
                )}
                {t.llm?.success && (
                  t.a2a?.success ? (
                    <div>
                      <Space size="small" wrap>
                        <Tag color="success">A2A 回复</Tag>
                        <Text type="secondary" style={{ fontSize: 12 }}>
                          {t.a2a.agent_name || t.agentLabel} · {t.a2a.latency_ms || 0} ms
                          {t.a2a.task_id ? ` · Task ${t.a2a.task_id}` : ''}
                          {t.a2a.task_state ? ` · ${t.a2a.task_state}` : ''}
                        </Text>
                      </Space>
                      {t.a2a.response ? (
                        <pre style={{ margin: '6px 0 0', padding: 10, whiteSpace: 'pre-wrap', wordBreak: 'break-word', background: '#f0fdf4', border: '1px solid #bbf7d0', borderRadius: 8, fontSize: 13, fontFamily: 'ui-monospace, Consolas, monospace' }}>{t.a2a.response}</pre>
                      ) : (
                        <div style={{ marginTop: 6 }}><Text type="secondary">Agent 已完成任务，但未返回文本回复。</Text></div>
                      )}
                    </div>
                  ) : t.canceled ? (
                    <Alert type="warning" showIcon message="大模型已生成回答，但已取消等待 A2A Agent" description={t.error || '已取消'} />
                  ) : (
                    <Alert type="error" showIcon message="大模型已生成回答，但转发到 A2A Agent 失败" description={t.error || t.a2a?.error || '未知错误'} />
                  )
                )}
                <div style={{ marginTop: 6 }}><Text type="secondary" style={{ fontSize: 12 }}>本轮总耗时 {t.totalLatencyMs || 0} ms</Text></div>
              </div>
            ))}
            {streamState && (
              <div key={streamState.requestId} style={{ marginBottom: 16 }}>
                <div style={{ display: 'flex', justifyContent: 'flex-end', marginBottom: 8 }}>
                  <div style={{ background: '#eff6ff', border: '1px solid #bfdbfe', borderRadius: 10, padding: '8px 12px', maxWidth: '88%' }}>
                    <Text type="secondary" style={{ fontSize: 12 }}>你 · 正在发送 · {streamState.modelLabel} → {streamState.agentLabel}</Text>
                    <pre style={{ margin: '4px 0 0', whiteSpace: 'pre-wrap', wordBreak: 'break-word', fontFamily: 'inherit', fontSize: 13 }}>{streamState.prompt}</pre>
                  </div>
                </div>
                <div>
                  <Space size="small" wrap>
                    <Tag color="processing">大模型输出（实时）</Tag>
                    <Text type="secondary" style={{ fontSize: 12 }}>{streamState.modelLabel}</Text>
                    {chatBusy && <Button size="small" danger onClick={cancelChat}>取消生成</Button>}
                  </Space>
                  {streamState.reasoning && (
                    <details style={{ marginTop: 6 }}>
                      <summary style={{ cursor: 'pointer', fontSize: 12, color: '#8b95a5' }}>推理过程（实时，{streamState.reasoning.length} 字符）</summary>
                      <pre style={{ margin: '6px 0 0', padding: 10, whiteSpace: 'pre-wrap', wordBreak: 'break-word', background: '#f8fafc', border: '1px solid #e2e8f0', borderRadius: 8, fontSize: 12, color: '#64748b', fontFamily: 'ui-monospace, Consolas, monospace' }}>{streamState.reasoning}</pre>
                    </details>
                  )}
                  <pre style={{ margin: '6px 0 0', padding: 10, whiteSpace: 'pre-wrap', wordBreak: 'break-word', background: '#fff', border: '1px solid #e2e6ed', borderRadius: 8, fontSize: 13, fontFamily: 'ui-monospace, Consolas, monospace' }}>{streamState.content || '等待模型输出…'}</pre>
                  <div style={{ marginTop: 6 }}>
                    <Text type="secondary" style={{ fontSize: 12 }}><SyncOutlined spin /> 正在接收流式输出；模型完成后自动转发给 A2A Agent 并等待回复…</Text>
                  </div>
                </div>
              </div>
            )}
          </div>
        )}
        {chatError && chatTurns.length === 0 && (
          <Alert type="error" showIcon style={{ marginBottom: 12 }} message={chatError} />
        )}
        <TextArea
          rows={3}
          value={chatInput}
          onChange={e => setChatInput(e.target.value)}
          disabled={chatBusy}
          placeholder="输入想让大模型回答并发送给 A2A Agent 的内容，例如：请用一句话介绍你能提供哪些帮助"
          onKeyDown={e => {
            if ((e.ctrlKey || e.metaKey) && e.key === 'Enter' && !e.nativeEvent?.isComposing) {
              e.preventDefault()
              sendChat()
            }
          }}
        />
        <div style={{ marginTop: 10, display: 'flex', alignItems: 'center', gap: 12, flexWrap: 'wrap' }}>
          <Button
            type="primary"
            icon={<ThunderboltOutlined />}
            loading={chatBusy}
            disabled={!selectedModel || !selectedAgent || !chatInput.trim()}
            onClick={sendChat}
          >
            大模型生成并发送给 A2A
          </Button>
          <Text type="secondary" style={{ fontSize: 12 }}>Ctrl + Enter 快速发送；每次发送先调用大模型，再把模型回答作为消息转发给所选 Agent。</Text>
          {chatBusy && <Text type="secondary" style={{ fontSize: 12 }}><SyncOutlined spin /> 正在调用大模型并等待 A2A Agent 回复…</Text>}
        </div>
      </Card>
      <Modal title="新增大模型配置" open={modalOpen} onOk={save} onCancel={() => { if (!saving) setModalOpen(false) }} width={500} okText="添加" cancelText="取消" confirmLoading={saving}>
          <Form form={form} layout="vertical">
            <Form.Item name="base" label="Base URL" rules={[{ required: true, message: '请填写 Base URL' }]}><Input placeholder="https://api.openai.com/v1" /></Form.Item>
            <Form.Item name="key" label="API Key（支持 env:变量名 / file:路径，推荐不要直接保存明文）"><Input.Password placeholder="env:OPENAI_KEY" autoComplete="off" /></Form.Item>
            <Form.Item name="model" label="模型名"><Input placeholder="gpt-4o" /></Form.Item>
            <Form.Item name="temp" label="temperature" rules={[temperatureRule]} extra="留空默认 0.7；填 0 则保留 0"><Input placeholder="0.7" /></Form.Item>
            <Form.Item name="max" label="max_tokens（0 = 不传，使用服务端默认值）" rules={[maxTokensRule]} extra="带 reasoning 的模型请留空或设置足够大（如 512+），过小会只有推理 token 没有正文"><Input placeholder="0" /></Form.Item>
            <Form.Item name="system" label="System Prompt（可选）"><TextArea rows={2} placeholder="例如：你是一名资深技术专家，请用简洁专业的中文回答。" /></Form.Item>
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
    if (loading) return
    setLoading(true)
    setReport(null) // 清掉旧报告，后续失败时不会把旧结果误当本次校验结果
    try {
      const msg = await call('PickAndValidateConnector', spec)
      if (msg === '' || msg === undefined || msg === null) return // 用户取消
      if (typeof msg !== 'string') {
        message.error('校验失败：后端返回结果异常')
        return
      }
      if (msg.trim() === '') return // 空白同样视为取消
      if (msg.startsWith('ERROR:')) {
        message.error(msg)
        return
      }
      const rep = await call('GetConnectorReport')
      if (!isRecord(rep)) {
        // null / 字符串（如 'ERROR: ...'）/ 数组都不是有效报告，不能沿用旧 report 报成功
        message.error(typeof rep === 'string' && rep.startsWith('ERROR:') ? rep : '校验完成，但未能读取校验报告，请重试')
        return
      }
      setReport(rep)
      if (rep.ok) message.success('校验通过')
      else message.warning(`发现 ${rep.errors ?? 0} 个阻断性问题`)
    } catch (e) {
      message.error('校验失败: ' + (e?.message || e))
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
              onChange={(value) => { setSpec(value); setReport(null) }}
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
              {h.time}　{h.kind} {h.name}　{h.verdict ? `${h.verdict === 'pass' ? '✅ 通过' : h.verdict === 'warn' ? '⚠️ 警告' : h.verdict === 'fail' ? '❌ 失败' : '○ 未验证'}${h.assertions ? ` (${h.assertions} 条断言)` : ''}` : (h.connected ? '✅ 成功' : '❌ 失败')}　{h.latency_ms} ms
            </div>
          ))
        ) : <Empty description="暂无历史" />}
      </Card>
    </div>
  )
}
