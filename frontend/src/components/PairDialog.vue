<script setup lang="ts">
import { shallowRef, computed } from 'vue'
import Icon from './Icon.vue'
import { CancelPair, RespondPairRequest } from '../../bindings/clipsync/app'
import { useAppState } from '../composables/useAppState'
import { useToast } from '../composables/useToast'

const state = useAppState()
const toast = useToast()

const submitting = shallowRef(false)
const cancelling = shallowRef(false)

const sortedRequests = computed(() =>
  [...state.pairRequests.value].sort((a, b) => a.time.localeCompare(b.time))
)

const activeIncoming = computed(() => sortedRequests.value[0] ?? null)
const activeOutgoing = computed(() => state.outgoingPair.value)

function splitCodeDigits(code: string | undefined): string[] {
  if (!code || code.length !== 6) return []
  return code.split('')
}

const incomingDigits = computed(() => splitCodeDigits(activeIncoming.value?.code))
const outgoingDigits = computed(() => splitCodeDigits(activeOutgoing.value?.code))

async function onRespond(accept: boolean) {
  const req = activeIncoming.value
  if (!req || submitting.value) return
  submitting.value = true
  try {
    const err = await RespondPairRequest(req.device_id, accept)
    if (err) {
      toast.err((accept ? '同意失败：' : '拒绝失败：') + err)
      await state.refreshPairRequests()
      return
    }
    if (accept) {
      toast.ok('已同意与 ' + req.name + ' 配对')
      await state.refreshAll()
    } else {
      toast.ok('已拒绝来自 ' + req.name + ' 的配对')
      await state.refreshPairRequests()
    }
  } finally {
    submitting.value = false
  }
}

async function onCancelOutgoing() {
  if (cancelling.value) return
  cancelling.value = true
  try {
    await CancelPair()
    await state.refreshOutgoingPair()
  } finally {
    cancelling.value = false
  }
}
</script>

<template>
  <Teleport to="body">
    <transition name="fade">
      <!-- 入站配对确认弹窗（全局置顶，任何标签页下均可第一时间看到并确认） -->
      <div
        v-if="activeIncoming"
        class="fixed inset-0 z-[70] flex items-center justify-center p-6"
      >
        <div class="absolute inset-0 bg-scrim backdrop-blur-sm"></div>
        <div
          class="relative w-full max-w-sm rounded-2xl bg-elevated border border-line shadow-pop overflow-hidden"
          role="dialog"
          aria-modal="true"
          aria-labelledby="pair-incoming-title"
        >
          <div class="p-5">
            <div class="flex items-start justify-between gap-3">
              <div class="flex items-center gap-3 min-w-0">
                <div
                  class="w-10 h-10 rounded-xl bg-accent/15 text-accent inline-flex items-center justify-center shrink-0"
                >
                  <Icon name="shield" :size="20" />
                </div>
                <div class="min-w-0">
                  <h3 id="pair-incoming-title" class="text-text text-[15px] font-semibold leading-snug">
                    收到配对请求
                  </h3>
                  <p class="text-xs text-muted mt-0.5">对方请求与本机双向同步剪贴板</p>
                </div>
              </div>
              <span v-if="sortedRequests.length > 1" class="pill pill-accent shrink-0">
                共 {{ sortedRequests.length }} 条
              </span>
            </div>

            <div class="mt-4 rounded-xl bg-overlay border border-hairline px-3.5 py-3">
              <div class="text-sm font-medium text-text truncate">{{ activeIncoming.name }}</div>
              <div class="text-xs text-muted font-mono mt-0.5 truncate">{{ activeIncoming.addr }}</div>
            </div>

            <div v-if="incomingDigits.length === 6" class="mt-4">
              <div class="text-xs text-muted text-center mb-2">请核对双方屏幕上的 6 位配对码一致</div>
              <div class="flex items-center justify-center gap-1.5">
                <template v-for="(digit, idx) in incomingDigits" :key="idx">
                  <span v-if="idx === 3" class="w-1.5 text-center text-muted font-mono">-</span>
                  <span
                    class="w-9 h-11 rounded-xl bg-overlay border border-line inline-flex items-center justify-center font-mono text-lg font-semibold text-accent"
                  >
                    {{ digit }}
                  </span>
                </template>
              </div>
            </div>
          </div>

          <div class="flex gap-2 px-5 pb-5 pt-1">
            <button
              type="button"
              class="btn btn-ghost flex-1"
              :disabled="submitting"
              @click="onRespond(false)"
            >
              拒绝
            </button>
            <button
              type="button"
              class="btn btn-primary flex-1"
              :disabled="submitting"
              @click="onRespond(true)"
            >
              同意配对
            </button>
          </div>
        </div>
      </div>

      <!-- 出站配对等待弹窗（实时显示 6 位核对码并支持随时取消） -->
      <div
        v-else-if="activeOutgoing"
        class="fixed inset-0 z-[70] flex items-center justify-center p-6"
      >
        <div class="absolute inset-0 bg-scrim backdrop-blur-sm"></div>
        <div
          class="relative w-full max-w-sm rounded-2xl bg-elevated border border-line shadow-pop overflow-hidden"
          role="dialog"
          aria-modal="true"
          aria-labelledby="pair-outgoing-title"
        >
          <div class="p-5">
            <div class="flex items-center gap-3">
              <div
                class="w-10 h-10 rounded-xl bg-accent/15 text-accent inline-flex items-center justify-center shrink-0"
              >
                <Icon name="link" :size="20" class="animate-pulse-soft" />
              </div>
              <div class="min-w-0">
                <h3 id="pair-outgoing-title" class="text-text text-[15px] font-semibold leading-snug">
                  {{ outgoingDigits.length === 6 ? '等待对方确认配对' : '正在连接目标设备…' }}
                </h3>
                <p class="text-xs text-muted mt-0.5 truncate">
                  {{ activeOutgoing.name }} · <span class="font-mono">{{ activeOutgoing.addr }}</span>
                </p>
              </div>
            </div>

            <div v-if="outgoingDigits.length === 6" class="mt-4">
              <div class="text-xs text-muted text-center mb-2">
                请在对方弹出的窗口中核对以下 6 位数字并点击「同意配对」
              </div>
              <div class="flex items-center justify-center gap-1.5">
                <template v-for="(digit, idx) in outgoingDigits" :key="idx">
                  <span v-if="idx === 3" class="w-1.5 text-center text-muted font-mono">-</span>
                  <span
                    class="w-9 h-11 rounded-xl bg-overlay border border-line inline-flex items-center justify-center font-mono text-lg font-semibold text-accent"
                  >
                    {{ digit }}
                  </span>
                </template>
              </div>
            </div>
            <div
              v-else
              class="mt-4 rounded-xl bg-overlay border border-hairline px-3.5 py-3 text-xs text-muted text-center"
            >
              正在建立连接并生成安全核对码…
            </div>
          </div>

          <div class="px-5 pb-5 pt-1">
            <button
              type="button"
              class="btn btn-ghost w-full"
              :disabled="cancelling"
              @click="onCancelOutgoing"
            >
              取消配对
            </button>
          </div>
        </div>
      </div>
    </transition>
  </Teleport>
</template>

<style scoped>
.fade-enter-active,
.fade-leave-active {
  transition: opacity 0.18s ease;
}
.fade-enter-from,
.fade-leave-to {
  opacity: 0;
}
</style>
