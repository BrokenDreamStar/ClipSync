import { ref, computed, onMounted, onBeforeUnmount } from 'vue'
import {
  GetConfig,
  GetPeers,
  GetDiscovered,
  GetConnectedPeers,
  GetHistory,
  GetPairRequests,
  GetOutgoingPair,
} from '../../bindings/clipsync/app'
import { Events } from '@wailsio/runtime'
import type { ConfigView, HistoryView, PeerView } from '../../bindings/clipsync/models'
import type {
  DiscoveredPeer,
  OutgoingPair,
  PairRequest,
} from '../../bindings/clipsync/internal/engine/models'

// 数据形状以生成的 models 为唯一事实来源；沿用旧别名保持下游导入不变。
export type HistoryItem = HistoryView
export type AppConfig = ConfigView
export type { PeerView, DiscoveredPeer, OutgoingPair, PairRequest }

const cfg = ref<AppConfig | null>(null)
const peers = ref<PeerView[]>([])
const discovered = ref<DiscoveredPeer[]>([])
const connected = ref<string[]>([])
const history = ref<HistoryItem[]>([])
const pairRequests = ref<PairRequest[]>([])
const outgoingPair = ref<OutgoingPair | null>(null)

const onlineCount = computed(() => peers.value.filter((p) => p.online).length)

const onlineLabel = computed(() => {
  const count = onlineCount.value || connected.value.length
  if (count === 0) return '未连接'
  return count === 1 ? '已连接' : `已连接 ${count} 台`
})

// debounce 把高频触发的事件（如 engine:history 每次复制都发）合并成一次拉取/重渲染，
// 避免连续事件风暴带来整表刷新与界面卡顿。
function debounce(fn: () => void, wait: number) {
  let timer: ReturnType<typeof setTimeout> | undefined
  return () => {
    if (timer) clearTimeout(timer)
    timer = setTimeout(fn, wait)
  }
}

async function refreshAll() {
  // v3 绑定下，(T, string) 双返回值方法 resolve 为元组；第二项空串为成功。
  const [cfgV, p, d, cp, histV, pr, op] = await Promise.all([
    GetConfig(),
    GetPeers(),
    GetDiscovered(),
    GetConnectedPeers(),
    GetHistory(),
    GetPairRequests(),
    GetOutgoingPair(),
  ])
  cfg.value = cfgV[0]
  peers.value = p ?? []
  discovered.value = d ?? []
  connected.value = cp ?? []
  history.value = histV[0] ?? []
  pairRequests.value = pr ?? []
  outgoingPair.value = op ?? null
}

async function refreshHistory() {
  const [items] = await GetHistory()
  history.value = items ?? []
}

async function refreshPeers() {
  const [p, cp] = await Promise.all([GetPeers(), GetConnectedPeers()])
  peers.value = p ?? []
  connected.value = cp ?? []
}

async function refreshDiscovered() {
  discovered.value = (await GetDiscovered()) ?? []
}

async function refreshPairRequests() {
  pairRequests.value = (await GetPairRequests()) ?? []
}

async function refreshOutgoingPair() {
  outgoingPair.value = (await GetOutgoingPair()) ?? null
}

const refreshHistoryDebounced = debounce(refreshHistory, 120)
const refreshPeersDebounced = debounce(refreshPeers, 100)
const refreshDiscoveredDebounced = debounce(refreshDiscovered, 120)

// 引用计数单例订阅：Sidebar 与多个 KeepAlive 视图同时调用 useAppState 时，
// Wails 事件监听器只绑定一次，避免切换标签页造成重复监听与 N 倍重复请求。
let subscriberCount = 0

export function useAppState() {
  onMounted(() => {
    subscriberCount++
    if (subscriberCount === 1) {
      void refreshAll()
      Events.On('engine:history', refreshHistoryDebounced)
      Events.On('engine:peers', refreshPeersDebounced)
      Events.On('engine:discovered', refreshDiscoveredDebounced)
      Events.On('engine:config', refreshAll)
      Events.On('engine:pair_request', refreshPairRequests)
      Events.On('engine:outgoing_pair', refreshOutgoingPair)
    }
  })

  onBeforeUnmount(() => {
    subscriberCount = Math.max(0, subscriberCount - 1)
    if (subscriberCount === 0) {
      Events.Off('engine:history')
      Events.Off('engine:peers')
      Events.Off('engine:discovered')
      Events.Off('engine:config')
      Events.Off('engine:pair_request')
      Events.Off('engine:outgoing_pair')
    }
  })

  return {
    cfg,
    peers,
    discovered,
    connected,
    history,
    pairRequests,
    outgoingPair,
    onlineCount,
    onlineLabel,
    refreshAll,
    refreshHistory,
    refreshPeers,
    refreshDiscovered,
    refreshPairRequests,
    refreshOutgoingPair,
  }
}
