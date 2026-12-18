<script setup lang="ts">
import { computed } from 'vue'
import {
  cancelReleasePolling,
  loadReleases,
  publishDraft,
  rollbackToRelease,
  state
} from '../store/editor'

const stateLabel: Record<string, string> = {
  STATE_UNSPECIFIED: '未指定',
  PENDING: '待处理',
  VALIDATING: '校验/准备中',
  WAITING_DRAIN: '等待排空',
  ACTIVE: '已生效',
  REJECTED: '已拒绝',
  SUPERSEDED: '已被替代'
}

const stateClass: Record<string, string> = {
  ACTIVE: 'ok',
  WAITING_DRAIN: 'warn',
  PENDING: 'warn',
  VALIDATING: 'warn',
  REJECTED: 'err',
  SUPERSEDED: ''
}

const activeRelease = computed(() =>
  state.releases.find((release) => release.activationId === state.activeActivationId)
)

/** 发布前二次确认，明确本次绑定的修订与预期当前激活 ID。 */
async function confirmPublish(): Promise<void> {
  const message =
    `发布草稿 ${state.draftId} 修订 ${state.draftRevision}？\n` +
    `预期当前激活 ID：${state.activeActivationId || '（空，首次激活）'}\n` +
    (state.validation
      ? `最近校验：${state.validation.passed ? '通过' : '未通过'}`
      : '尚未运行校验，服务端将重新校验，未通过会被拒绝。')
  if (!window.confirm(message)) return
  await publishDraft()
}

/** 回退到历史版本：同样带预期当前激活 ID，服务端做占用与兼容检查。 */
async function confirmRollback(releaseId: string): Promise<void> {
  if (!window.confirm(`回退到 releaseId ${releaseId}？将新建一条激活记录并经过同一检查。`)) return
  await rollbackToRelease(releaseId)
}

function formatTime(value?: string): string {
  if (!value) return '—'
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString()
}

/** 历史/最近发布的原因摘要（REJECTED 与 WAITING_DRAIN 必须可见）。 */
function reasonText(issues?: Array<{ severity?: string; message: string }>): string {
  const list = (issues ?? []).filter((item) => item.message)
  const blocking = list.filter((item) => item.severity === 'ERROR')
  return (blocking.length > 0 ? blocking : list)
    .slice(0, 3)
    .map((item) => item.message)
    .join('；')
}
</script>

<template>
  <div>
    <div class="status-line" :class="state.status.kind">{{ state.status.text }}</div>

    <section class="section">
      <h3>发布</h3>
      <div class="kv">
        <span>草稿</span><span class="mono">{{ state.draftId || '—' }}</span>
        <span>修订</span><span class="mono">{{ state.draftRevision }}</span>
        <span>当前激活</span><span class="mono">{{ state.activeActivationId || '（空）' }}</span>
        <span>最近校验</span>
        <span>
          <span v-if="state.validation" class="badge" :class="state.validation.passed ? 'ok' : 'err'">
            {{ state.validation.passed ? '通过' : '未通过' }}
          </span>
          <span v-else class="muted">未运行</span>
        </span>
      </div>
      <div class="btn-row" style="margin-top: 6px">
        <button class="btn primary" :disabled="state.publishBusy || state.readonly" @click="confirmPublish">
          {{ state.publishBusy ? '处理中…' : '发布当前草稿修订' }}
        </button>
        <button class="btn ghost" :disabled="state.releasesBusy" @click="loadReleases">刷新历史</button>
        <button v-if="state.releasePolling" class="btn ghost" @click="cancelReleasePolling">
          取消轮询
        </button>
      </div>
      <div v-if="state.lastActivationId" class="small" style="margin-top: 6px">
        本次 activationId：<span class="mono">{{ state.lastActivationId }}</span>
        <span v-if="state.releaseState" class="badge" :class="stateClass[state.releaseState]">
          {{ stateLabel[state.releaseState] ?? state.releaseState }}
        </span>
      </div>
      <p class="small muted" style="margin-top: 6px">
        发布使用界面读到的确切激活 ID 做比较交换；首次激活显式传空值。受理后按 activationId 轮询状态，
        处于等待排空时保留原授权。
      </p>
    </section>

    <section class="section">
      <h3>激活状态</h3>
      <div v-if="state.releaseState" class="small">
        最近状态：
        <span class="badge" :class="stateClass[state.releaseState]">
          {{ stateLabel[state.releaseState] ?? state.releaseState }}
        </span>
        <span v-if="state.releasePolling" class="muted"> · 轮询中（可取消）</span>
      </div>
      <div v-else class="small muted">尚未发起发布或回退。</div>
      <div v-if="state.releaseState === 'WAITING_DRAIN'" class="reason-box warn">
        仍有活跃任务占用旧版本，服务端保留原授权并等待排空。
        <span v-if="reasonText(state.releaseIssues)">原因：{{ reasonText(state.releaseIssues) }}</span>
      </div>
      <div v-else-if="state.releaseState === 'REJECTED'" class="reason-box err">
        发布被拒绝。原因：{{ reasonText(state.releaseIssues) || '校验或兼容性不满足' }}
      </div>
      <ul v-if="state.releaseIssues.length > 0 && state.releaseState !== 'WAITING_DRAIN'" class="issue-list" style="margin-top: 6px">
        <li v-for="(issue, index) in state.releaseIssues" :key="index" :class="`sev-${issue.severity ?? 'INFO'}`">
          <div class="code">{{ issue.code }}</div>
          <div class="msg">{{ issue.message }}</div>
          <div class="loc">{{ issue.documentId }} {{ issue.objectId }} {{ issue.fieldPath }}</div>
        </li>
      </ul>
    </section>

    <section class="section">
      <h3>发布与回退历史</h3>
      <div v-if="state.releases.length === 0" class="empty">
        暂无历史。发布或回退后显示激活记录；接口未就绪时此处为空。
      </div>
      <table v-else class="grid">
        <thead>
          <tr><th>激活 ID</th><th>releaseId</th><th>状态</th><th>原因</th><th>发起</th><th></th></tr>
        </thead>
        <tbody>
          <tr v-for="release in state.releases" :key="release.activationId">
            <td class="mono">{{ release.activationId }}</td>
            <td class="mono">{{ release.releaseId }}</td>
            <td>
              <span class="badge" :class="stateClass[release.state]">
                {{ stateLabel[release.state] ?? release.state }}
              </span>
            </td>
            <td class="small">
              {{ reasonText(release.issues) || (release.state === 'WAITING_DRAIN' ? '等待旧版本任务排空' : '—') }}
            </td>
            <td class="small">{{ formatTime(release.requestedAt) }}<br />{{ release.requestedBy || '' }}</td>
            <td>
              <button
                class="btn small"
                :disabled="state.publishBusy || state.readonly || release.activationId === state.activeActivationId"
                @click="confirmRollback(release.releaseId)"
              >
                回退
              </button>
            </td>
          </tr>
        </tbody>
      </table>
      <p v-if="activeRelease" class="small muted" style="margin-top: 6px">
        当前生效：{{ activeRelease.releaseId }}（{{ activeRelease.activationId }}）
      </p>
    </section>
  </div>
</template>

<style scoped>
.kv {
  display: grid;
  grid-template-columns: 78px 1fr;
  gap: 4px 6px;
  font-size: 12px;
}

.kv > span:nth-child(odd) {
  color: var(--muted);
}

.reason-box {
  margin-top: 6px;
  padding: 6px 8px;
  border-radius: 5px;
  font-size: 11px;
  line-height: 1.5;
}

.reason-box.warn {
  border: 1px solid #f59e0b;
  background: #fffbeb;
  color: #92400e;
}

.reason-box.err {
  border: 1px solid #dc2626;
  background: #fef2f2;
  color: #991b1b;
}
</style>
