<script setup lang="ts">
import { computed } from 'vue'
import { focusIssue, state, validateDraft } from '../store/editor'
import type { Severity } from '../api/contracts'

const errorCount = computed(() => state.issues.filter((i) => i.severity === 'ERROR').length)
const warningCount = computed(() => state.issues.filter((i) => i.severity === 'WARNING').length)
const infoCount = computed(() => state.issues.filter((i) => (i.severity ?? 'INFO') === 'INFO').length)

const documentOptions = computed(() => {
  const ids = new Set(state.issues.map((i) => i.documentId).filter(Boolean) as string[])
  return [...ids].sort()
})

/** 按级别与文档过滤，便于在大站点按图定位问题。 */
const filtered = computed(() =>
  state.issues.filter((issue) => {
    if (state.issueSeverity !== 'ALL' && (issue.severity ?? 'INFO') !== state.issueSeverity) return false
    if (state.issueDocumentId && issue.documentId !== state.issueDocumentId) return false
    return true
  })
)

function severityLabel(severity: Severity | undefined): string {
  return severity === 'ERROR' ? '阻断' : severity === 'WARNING' ? '警告' : '提示'
}

function severityClass(severity: Severity | undefined): string {
  return `sev-${severity ?? 'INFO'}`
}

function issueLocation(documentId?: string, objectId?: string, fieldPath?: string): string {
  return [documentId, objectId, fieldPath].filter(Boolean).join(' · ')
}
</script>

<template>
  <div>
    <div class="status-line" :class="state.status.kind">{{ state.status.text }}</div>
    <div class="btn-row" style="margin-bottom: 8px">
      <button class="btn primary" :disabled="state.loading || !state.draftId" @click="validateDraft">
        运行校验（修订 {{ state.draftRevision }}）
      </button>
      <span v-if="state.validation" class="badge" :class="state.validation.passed ? 'ok' : 'err'">
        {{ state.validation.passed ? '通过' : '未通过' }}
      </span>
      <span v-if="errorCount" class="badge err">阻断 {{ errorCount }}</span>
      <span v-if="warningCount" class="badge warn">警告 {{ warningCount }}</span>
      <span v-if="infoCount" class="badge">提示 {{ infoCount }}</span>
    </div>

    <div class="filters">
      <select v-model="state.issueSeverity">
        <option value="ALL">全部级别</option>
        <option value="ERROR">阻断 ERROR</option>
        <option value="WARNING">警告 WARNING</option>
        <option value="INFO">提示 INFO</option>
      </select>
      <select v-model="state.issueDocumentId">
        <option value="">全部文档</option>
        <option v-for="documentId in documentOptions" :key="documentId" :value="documentId">{{ documentId }}</option>
      </select>
      <span class="small muted">{{ filtered.length }} / {{ state.issues.length }} 项</span>
    </div>

    <div v-if="state.validation && state.issues.length === 0" class="empty">
      校验通过：修订 {{ state.validation.draftRevision }} 未发现结构、引用或工位问题。
    </div>
    <div v-else-if="state.issues.length === 0" class="empty">
      暂无校验结果。编辑后点击“运行校验”，服务端按当前修订重新编译并返回定位问题。
    </div>
    <ul v-else class="issue-list">
      <li
        v-for="(issue, index) in filtered"
        :key="`${issue.code}-${index}`"
        :class="severityClass(issue.severity)"
        @click="focusIssue(issue)"
      >
        <div class="head">
          <span class="badge" :class="issue.severity === 'ERROR' ? 'err' : issue.severity === 'WARNING' ? 'warn' : ''">
            {{ severityLabel(issue.severity) }}
          </span>
          <span class="code">{{ issue.code }}</span>
        </div>
        <div class="msg">{{ issue.message }}</div>
        <div class="loc">{{ issueLocation(issue.documentId, issue.objectId || issue.subject, issue.fieldPath) }}</div>
      </li>
    </ul>
    <p class="small muted" style="margin-top: 8px">
      点击问题可定位到所属地图与对象。校验结果以 rcs-map 编译结论为准；本地只做结构预检。
    </p>
  </div>
</template>

<style scoped>
.filters {
  display: flex;
  gap: 6px;
  align-items: center;
  margin-bottom: 8px;
  flex-wrap: wrap;
}

.filters select {
  padding: 3px 5px;
  border: 1px solid var(--line-strong);
  border-radius: 5px;
  font-size: 11px;
}

.issue-list .head {
  display: flex;
  gap: 6px;
  align-items: center;
}
</style>
