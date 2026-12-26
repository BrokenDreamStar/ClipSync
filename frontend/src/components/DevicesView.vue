<script setup lang="ts">
import { shallowRef, computed } from 'vue'
import Icon from './Icon.vue'
import ConfirmDialog from './ConfirmDialog.vue'
import {
  RemovePeer,
  ScanNow,
  PairWith,
  PairDiscovered,
  RespondPairRequest,
} from '../../bindings/clipsync/app'
import { useAppState, type PeerView } from '../composables/useAppState'
import { useToast } from '../composables/useToast'

const state = useAppState()
const toast = useToast()

const pairingBusy = computed(() => state.outgoingPair.value !== null)

// 按 device_id 建立已配对表索引，供发现列表 O(1) 判断当前配对/鉴权状态。
const pairedByID = computed(() => {
  const map = new Map<string, PeerView>()
  for (const p of state.peers.value) {
    if (p.id) map.set(p.id, p)
  }
  return map
})

function pairedRecord(d: { device_id: string }): PeerView | undefined {
  return pairedByID.value.get(d.device_id)
}

const sortedDiscovered = computed(() =>
  [...state.discovered.value].sort((a, b) => a.name.localeCompare(b.name))
)
const sortedPeers = computed(() =>
  [...state.peers.value].sort((a, b) => a.name.localeCompare(b.name))
)
const sortedPairRequests = computed(() =>
  [...state.pairRequests.value].sort((a, b) => a.name.localeCompare(b.name))
)

function formatCode(code: string): string {
  if (!code || code.length !== 6) return code
  return `${code.slice(0, 3)}-${code.slice(3)}`
}

async function onScan() {
  await ScanNow()
  toast.ok('已发送扫描探测')
}

async function onPair(d: { device_id: string; name: string }) {
  if (pairingBusy.value) return
  const [peer, err] = await PairDiscovered(d.device_id)
  if (err) {
    if (err !== '已取消配对') {
      toast.err('配对失败：' + err)
    }
    return
  }
  toast.ok('配对成功：' + peer.name)
  await state.refreshAll()
}

async function onRepair(p: PeerView) {
  if (pairingBusy.value) return
  // 若设备当前已在局域网发现列表，优先走最新发现地址；否则回退上次已知地址重配。
  const [peer, err] = p.id ? await PairDiscovered(p.id) : await PairWith(p.addr)
  if (err) {
    if (err !== '已取消配对') {
      toast.err('重新配对失败：' + err)
    }
    return
  }
  toast.ok('重新配对成功：' + peer.name)
  await state.refreshAll()
}

const manualAddr = shallowRef('')
const advancedOpen = shallowRef(false)

async function onAddManual() {
  const addr = manualAddr.value.trim()
  if (!addr || pairingBusy.value) return
  const [res, err] = await PairWith(addr)
  if (err) {
    if (err !== '已取消配对') {
      toast.err('配对失败：' + err)
    }
    return
  }
  manualAddr.value = ''
  toast.ok('配对成功：' + res.name)
  await state.refreshAll()
}

async function onAcceptRequest(d: { device_id: string; name: string }) {
  const err = await RespondPairRequest(d.device_id, true)
  if (err) {
    toast.err('同意失败：' + err)
    await state.refreshPairRequests()
    return
  }
  toast.ok('已同意来自 ' + d.name + ' 的配对')
  await state.refreshAll()
}

async function onRejectRequest(d: { device_id: string; name: string }) {
  const err = await RespondPairRequest(d.device_id, false)
  if (err) {
    toast.err('拒绝失败：' + err)
    await state.refreshPairRequests()
    return
  }
  toast.ok('已拒绝来自 ' + d.name + ' 的配对')
  await state.refreshPairRequests()
}

const pendingRemove = shallowRef<PeerView | null>(null)

function onRemove(p: PeerView) {
  pendingRemove.value = p
}

function cancelRemove() {
  pendingRemove.value = null
}

async function confirmRemove() {
  const target = pendingRemove.value
  if (!target) return
  pendingRemove.value = null
  const err = await RemovePeer(target.id || target.addr)
  if (err) {
    toast.err('解除配对失败：' + err)
    return
  }
  toast.ok('已解除与 ' + target.name + ' 的配对')
  await state.refreshAll()
}

const removeConfirmMessage = computed(() => {
  const p = pendingRemove.value
  if (!p) return ''
  return p.online
    ? `确定解除与「${p.name}」的配对？将立即断开连接并同步通知对方移除。`
    : `确定解除与「${p.name}」的配对？删除后将不再自动连接该设备。`
})
</script>

<template>
  <div class="pb-4">
    <header class="flex items-end justify-between gap-4 mb-8">
      <div>
        <h1 class="text-[22px] font-semibold text-text leading-tight">设备</h1>
        <p class="text-sm text-muted mt-1">扫描局域网内的其他 ClipSync 设备并建立安全配对</p>
      </div>
      <button type="button" class="btn btn-ghost h-8 px-3 shrink-0" @click="onScan">
        <Icon name="refresh" :size="15" />
        立即扫描
      </button>
    </header>

    <!-- 入站配对请求列表（与全局弹窗同步） -->
    <section v-if="sortedPairRequests.length > 0" class="mb-10">
      <div class="flex items-baseline justify-between mb-1.5">
        <h2 class="text-[15px] font-semibold text-text">配对请求</h2>
        <span class="text-xs text-muted">{{ sortedPairRequests.length }} 条待确认</span>
      </div>
      <ul>
        <li
          v-for="r in sortedPairRequests"
          :key="r.device_id"
          class="flex items-center gap-3 py-3 border-t border-hairline"
        >
          <div class="flex-1 min-w-0">
            <div class="flex items-center gap-2.5 flex-wrap">
              <span class="text-sm font-medium text-text">{{ r.name }}</span>
              <span class="text-xs text-muted font-mono">{{ r.addr }}</span>
              <span v-if="r.code" class="pill pill-accent font-mono">
                核对码 {{ formatCode(r.code) }}
              </span>
            </div>
            <div class="text-xs text-muted mt-0.5">请求与本机同步剪贴板</div>
          </div>
          <button
            type="button"
            class="btn btn-primary h-8 px-3.5 shrink-0"
            @click="onAcceptRequest(r)"
          >
            同意
          </button>
          <button
            type="button"
            class="btn btn-ghost h-8 px-3.5 shrink-0"
            @click="onRejectRequest(r)"
          >
            拒绝
          </button>
        </li>
      </ul>
    </section>

    <!-- 发现的设备 -->
    <section class="mb-10">
      <div class="flex items-baseline justify-between mb-1.5">
        <h2 class="text-[15px] font-semibold text-text">发现的设备</h2>
        <span class="text-xs text-muted">{{ sortedDiscovered.length }} 台在线</span>
      </div>

      <div v-if="sortedDiscovered.length === 0" class="py-8 text-center">
        <div
          class="mx-auto w-10 h-10 rounded-xl bg-overlay inline-flex items-center justify-center text-muted mb-3"
        >
          <Icon name="radar" :size="18" />
        </div>
        <p class="text-sm text-text">暂未发现在线设备</p>
        <p class="text-xs text-muted mt-1">确保两台设备处于同一局域网并已启动 ClipSync</p>
      </div>

      <ul v-else>
        <li
          v-for="d in sortedDiscovered"
          :key="d.device_id"
          class="flex items-center gap-3 py-3 border-t border-hairline first:border-t-0"
        >
          <div class="flex-1 min-w-0">
            <div class="flex items-center gap-2.5">
              <span class="text-sm font-medium text-text truncate">{{ d.name }}</span>
              <span class="text-xs text-muted font-mono truncate">{{ d.addr }}</span>
            </div>
            <div class="text-xs text-muted mt-0.5">
              <template v-if="pairedRecord(d)?.auth_failed">
                对方已解除配对，点击右侧可重新建立配对
              </template>
              <template v-else-if="pairedRecord(d)?.online">已建立同步连接</template>
              <template v-else>局域网在线</template>
            </div>
          </div>

          <button
            v-if="pairedRecord(d) && !pairedRecord(d)?.auth_failed"
            type="button"
            class="flex items-center gap-1.5 text-xs text-success shrink-0 cursor-default"
          >
            <Icon name="check-circle" :size="14" />
            {{ pairedRecord(d)?.online ? '已连接' : '已配对' }}
          </button>
          <button
            v-else-if="pairedRecord(d)?.auth_failed"
            type="button"
            class="btn btn-primary h-8 px-3.5 shrink-0"
            :disabled="pairingBusy"
            @click="onPair(d)"
          >
            重新配对
          </button>
          <button
            v-else
            type="button"
            class="btn btn-primary h-8 px-3.5 shrink-0"
            :disabled="pairingBusy"
            @click="onPair(d)"
          >
            配对
          </button>
        </li>
      </ul>
    </section>

    <!-- 已配对设备 -->
    <section class="mb-10">
      <div class="flex items-baseline justify-between mb-1.5">
        <h2 class="text-[15px] font-semibold text-text">已配对设备</h2>
        <span v-if="sortedPeers.length > 0" class="text-xs text-muted">
          {{ sortedPeers.length }} 台
        </span>
      </div>

      <div v-if="sortedPeers.length === 0" class="py-16 text-center">
        <div
          class="mx-auto w-12 h-12 rounded-2xl bg-overlay inline-flex items-center justify-center text-muted mb-4"
        >
          <Icon name="link" :size="22" />
        </div>
        <p class="text-sm text-text">尚未配对设备</p>
        <p class="text-xs text-muted mt-1">在上方发现列表中点击「配对」，核对配对码并确认后即自动互连</p>
      </div>

      <ul v-else>
        <li
          v-for="p in sortedPeers"
          :key="p.id || p.addr"
          class="flex items-center justify-between gap-3 py-3 border-t border-hairline first:border-t-0"
        >
          <div class="flex items-center gap-3 min-w-0">
            <div
              class="w-10 h-10 rounded-xl bg-overlay inline-flex items-center justify-center shrink-0"
              :class="p.online ? 'text-accent' : p.auth_failed ? 'text-warning' : 'text-muted'"
            >
              <Icon name="monitor" :size="17" />
            </div>
            <div class="min-w-0">
              <div class="text-sm font-medium text-text truncate">{{ p.name }}</div>
              <div class="text-xs text-muted font-mono truncate">{{ p.addr }}</div>
              <div class="flex items-center gap-1.5 text-[11px] mt-0.5">
                <template v-if="p.online">
                  <span class="w-1.5 h-1.5 rounded-full shrink-0 bg-success" />
                  <span class="text-success">在线</span>
                </template>
                <template v-else-if="p.auth_failed">
                  <span class="w-1.5 h-1.5 rounded-full shrink-0 bg-warning" />
                  <span class="text-warning">对方已解除配对</span>
                </template>
                <template v-else>
                  <span class="w-1.5 h-1.5 rounded-full shrink-0 bg-muted/60" />
                  <span class="text-muted">离线（自动重连中）</span>
                </template>
              </div>
            </div>
          </div>

          <div class="flex items-center gap-2 shrink-0">
            <button
              v-if="p.auth_failed"
              type="button"
              class="btn btn-primary h-8 px-3"
              :disabled="pairingBusy"
              @click="onRepair(p)"
            >
              重新配对
            </button>
            <button
              type="button"
              class="btn-icon"
              :title="'解除配对 ' + p.name"
              @click="onRemove(p)"
            >
              <Icon name="trash" :size="15" />
            </button>
          </div>
        </li>
      </ul>
    </section>

    <!-- 手动配对（跨网段 / VPN / ZeroTier / Tailscale 等 UDP 广播不可达场景） -->
    <section>
      <button
        type="button"
        class="text-xs text-muted hover:text-text transition flex items-center gap-1.5 cursor-pointer"
        @click="advancedOpen = !advancedOpen"
      >
        <span class="inline-block transition" :class="advancedOpen ? 'rotate-90' : ''">
          <Icon name="chevron-right" :size="14" />
        </span>
        手动配对 IP / 端口（跨网段 / 虚拟组网）
      </button>
      <div v-if="advancedOpen" class="mt-3 flex gap-2">
        <input
          v-model="manualAddr"
          class="input flex-1 font-mono"
          placeholder="host:port，如 192.168.1.20:9250（端口可省）"
          :disabled="pairingBusy"
          @keyup.enter="onAddManual"
        />
        <button
          type="button"
          class="btn btn-primary"
          :disabled="pairingBusy || !manualAddr.trim()"
          @click="onAddManual"
        >
          <Icon name="plus" :size="16" />
          发起配对
        </button>
      </div>
    </section>

    <ConfirmDialog
      :open="!!pendingRemove"
      title="解除设备配对"
      :message="removeConfirmMessage"
      confirm-text="解除配对"
      cancel-text="取消"
      danger
      @confirm="confirmRemove"
      @cancel="cancelRemove"
    />
  </div>
</template>
