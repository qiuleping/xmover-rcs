<script setup lang="ts">
import { computed, ref } from 'vue'
import {
  applyImport,
  clearImportPreview,
  exportCurrentMapLocal,
  exportDraftPackage,
  importCandidateStaleReason,
  loadDiff,
  previewImport,
  state
} from '../store/editor'

const fileInput = ref<HTMLInputElement | null>(null)

const changeLabel: Record<string, string> = {
  ADDED: '新增',
  REMOVED: '删除',
  MODIFIED: '修改'
}

const changeClass: Record<string, string> = {
  ADDED: 'ok',
  REMOVED: 'err',
  MODIFIED: 'warn'
}

const preview = computed(() => state.importPreview)
const totalMappings = computed(() =>
  (preview.value?.candidates ?? []).reduce((sum, candidate) => sum + candidate.mappings.length, 0)
)
/** 候选过期或草稿修订变化时禁止提交，并给出重新预览提示。 */
const staleReason = computed(() => importCandidateStaleReason())

function formatExpiry(value?: string): string {
  if (!value) return '未声明'
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString()
}

/** 读取用户选择的 JSON 文件并立即预览（不写草稿）。 */
async function onFileChange(ev: Event): Promise<void> {
  const input = ev.target as HTMLInputElement
  const file = input.files?.[0]
  if (!file) return
  const text = await file.text()
  state.importText = text
  await previewImport(text, state.importFormat)
  input.value = ''
}

function triggerFile(): void {
  fileInput.value?.click()
}

function formatBytes(value: string): string {
  return value.length > 42 ? `${value.slice(0, 20)}…${value.slice(-16)}` : value
}
</script>

<template>
  <div>
    <div class="status-line" :class="state.status.kind">{{ state.status.text }}</div>

    <section class="section">
      <h3>导入地图</h3>
      <p class="small muted">
        支持 RCS 编辑器导出 JSON（mapId）与仿真器几何 JSON（map_id）。预览只生成候选与待补映射，
        确认后才在单个事务内写入草稿。
      </p>
      <div class="field">
        <label>源格式</label>
        <select v-model="state.importFormat">
          <option value="auto">自动识别</option>
          <option value="rcs-edit-json">RCS 编辑器导出</option>
          <option value="xmover-geometry">仿真器几何</option>
        </select>
      </div>
      <div class="btn-row" style="margin-bottom: 6px">
        <input ref="fileInput" type="file" accept=".json,application/json" hidden @change="onFileChange" />
        <button class="btn" @click="triggerFile">选择 JSON 文件</button>
        <button class="btn" :disabled="state.importBusy || !state.importText" @click="previewImport(state.importText, state.importFormat)">
          预览粘贴内容
        </button>
      </div>
      <textarea
        v-model="state.importText"
        class="import-text"
        placeholder='粘贴编辑器 JSON，例如 {"mapId":"F3-A","nodes":[...],"edges":[...]}'
      ></textarea>

      <div v-if="preview" class="preview">
        <div class="small">
          <b>{{ preview.sourceFormat }}</b> · 修订 {{ preview.draftRevision }} · {{ preview.summary }} ·
          映射 {{ totalMappings }} 条
        </div>
        <div class="small muted" style="margin-top: 3px">
          候选有效期至：{{ formatExpiry(preview.expiresAt) }}
        </div>
        <div v-if="staleReason" class="stale-hint">
          {{ staleReason }}。请重新预览，或使用“清理候选”释放本次候选。
        </div>
        <table class="grid" style="margin-top: 5px">
          <thead><tr><th>候选文档</th><th>节点</th><th>边</th><th>工位</th></tr></thead>
          <tbody>
            <tr v-for="candidate in preview.candidates" :key="candidate.documentId">
              <td class="mono">{{ candidate.documentId }}</td>
              <td>{{ candidate.nodeCount }}</td>
              <td>{{ candidate.edgeCount }}</td>
              <td>{{ candidate.stationCount }}</td>
            </tr>
          </tbody>
        </table>
        <details v-if="totalMappings > 0" class="mappings">
          <summary>源 ID → 目标 ID 映射（{{ totalMappings }}）</summary>
          <div class="map-grid">
            <span v-for="mapping in preview.candidates.flatMap((c) => c.mappings).slice(0, 60)" :key="`${mapping.kind}-${mapping.sourceId}`" class="small mono">
              {{ mapping.kind }} {{ mapping.sourceId }} → {{ mapping.targetId }}
            </span>
          </div>
          <div v-if="totalMappings > 60" class="small muted">仅显示前 60 条。</div>
        </details>
        <ul v-if="preview.issues.length > 0" class="issue-list" style="margin-top: 6px">
          <li v-for="(issue, index) in preview.issues" :key="index" :class="`sev-${issue.severity ?? 'INFO'}`">
            <div class="code">{{ issue.code }}</div>
            <div class="msg">{{ issue.message }}</div>
            <div class="loc">{{ issue.objectId }} {{ issue.fieldPath }}</div>
          </li>
        </ul>
        <div class="btn-row" style="margin-top: 6px">
          <button
            class="btn primary"
            :disabled="state.importBusy || state.readonly || Boolean(staleReason)"
            @click="applyImport"
          >
            确认写入草稿
          </button>
          <button class="btn ghost" :disabled="state.importBusy" @click="clearImportPreview">
            清理候选
          </button>
        </div>
      </div>
    </section>

    <section class="section">
      <h3>导出</h3>
      <div class="btn-row">
        <button class="btn" :disabled="state.loading" @click="exportDraftPackage">导出草稿包（API）</button>
        <button class="btn ghost" :disabled="!state.currentMapId" @click="exportCurrentMapLocal">本地导出当前图</button>
      </div>
      <p class="small muted">
        草稿包声明格式版本、输入修订与每个文档摘要；本地导出仅用于编辑备份，不作为发布制品。
      </p>
    </section>

    <section class="section">
      <h3>版本差异</h3>
      <p class="small muted">
        基线发布：<span class="mono">{{ state.baseReleaseId || '未设置（草稿不是从发布创建）' }}</span>
      </p>
      <div class="btn-row">
        <button class="btn" :disabled="state.diffBusy || !state.baseReleaseId" @click="loadDiff">
          计算差异（修订 {{ state.draftRevision }}）
        </button>
      </div>
      <div v-if="state.diff">
        <div class="small" style="margin: 6px 0">
          对象变更 {{ state.diff.objects.length }} 项 · 受影响物理资源 {{ state.diff.affectedResources.length }} 项
        </div>
        <div v-for="(item, index) in state.diff.objects.slice(0, 80)" :key="index" class="diff-item">
          <div class="head">
            <span class="badge" :class="changeClass[item.changeType]">{{ changeLabel[item.changeType] }}</span>
            <span class="mono">{{ item.documentId }}/{{ item.objectId }}</span>
            <span class="small muted">{{ item.fieldPath }}</span>
          </div>
          <details>
            <summary class="small muted">查看前后值</summary>
            <pre v-if="item.before">{{ formatBytes(item.before) }}</pre>
            <pre v-if="item.after">{{ formatBytes(item.after) }}</pre>
          </details>
        </div>
        <div v-if="state.diff.objects.length > 80" class="small muted">仅显示前 80 项。</div>
        <div v-if="state.diff.affectedResources.length > 0" style="margin-top: 8px">
          <h3>受影响资源</h3>
          <table class="grid">
            <thead><tr><th>物理资源</th><th>文档</th><th>原因</th></tr></thead>
            <tbody>
              <tr v-for="resource in state.diff.affectedResources" :key="resource.physicalResourceId">
                <td class="mono">{{ resource.physicalResourceId }}</td>
                <td>{{ resource.documentIds.join(', ') }}</td>
                <td>{{ resource.reason }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </section>
  </div>
</template>

<style scoped>
.import-text {
  width: 100%;
  min-height: 76px;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 11px;
  border: 1px solid var(--line-strong);
  border-radius: 5px;
  padding: 5px;
  resize: vertical;
}

.preview {
  margin-top: 8px;
}

.stale-hint {
  margin-top: 5px;
  padding: 5px 7px;
  border: 1px solid #f59e0b;
  border-radius: 5px;
  background: #fffbeb;
  color: #92400e;
  font-size: 11px;
}

.mappings {
  margin-top: 6px;
  font-size: 11px;
}

.map-grid {
  display: grid;
  gap: 2px;
  max-height: 120px;
  overflow: auto;
  margin-top: 3px;
}
</style>
