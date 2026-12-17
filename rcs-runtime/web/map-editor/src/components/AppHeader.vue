<script setup lang="ts">
import { ref } from 'vue'
import {
  createDraft,
  isDirty,
  loadDraft,
  redo,
  saveAllDocuments,
  saveCurrentDocument,
  setApiMode,
  state,
  undo
} from '../store/editor'
import type { ApiMode } from '../api'

const baseReleaseId = ref('')

/** 新建草稿：可选从发布版本创建，初始文档为发布快照。 */
async function onCreate(): Promise<void> {
  await createDraft(baseReleaseId.value.trim())
}

/** 加载草稿：沿用输入框中的草稿 ID。 */
async function onLoad(): Promise<void> {
  await loadDraft(state.draftId)
}

/** 切换接口实现（mock 用于后端 RPC 未就绪时演示，不写入生产数据）。 */
function onModeChange(event: Event): void {
  const mode = (event.target as HTMLSelectElement).value as ApiMode
  setApiMode(mode)
}
</script>

<template>
  <header class="app-header">
    <h1>RCS 地图编辑器</h1>
    <input v-model="state.siteId" placeholder="站点 siteId" size="10" />
    <input v-model="state.token" type="password" placeholder="管理令牌" size="12" />
    <input v-model="state.draftId" class="wide" placeholder="草稿 ID" size="18" />
    <input v-model="baseReleaseId" placeholder="基线 releaseId（可选）" size="16" />
    <button class="btn primary" :disabled="state.loading" @click="onCreate">新建草稿</button>
    <button class="btn" :disabled="state.loading" @click="onLoad">加载草稿</button>
    <button class="btn" :disabled="state.saving || state.readonly" @click="saveCurrentDocument">保存当前图</button>
    <button class="btn" :disabled="state.saving || state.readonly || !isDirty()" @click="saveAllDocuments">
      批量保存
    </button>
    <button class="btn ghost" :disabled="state.readonly" title="Ctrl+Z" @click="undo">撤销</button>
    <button class="btn ghost" :disabled="state.readonly" title="Ctrl+Shift+Z" @click="redo">重做</button>
    <span class="sep"></span>
    <label class="meta">
      接口
      <select :value="state.apiMode" class="mode-select" @change="onModeChange">
        <option value="http">HTTP</option>
        <option value="mock">本地模拟</option>
      </select>
    </label>
    <span class="meta">修订 {{ state.draftRevision }}</span>
    <span class="meta">激活 {{ state.activeActivationId || '无' }}</span>
    <span v-if="isDirty()" class="badge warn">未保存 {{ state.dirtyDocs.length }} 图</span>
    <span v-if="state.readonly" class="badge readonly">READ_ONLY</span>
    <span v-if="state.missingRpcs.length > 0" class="badge warn" :title="state.missingRpcs.join('\n')">
      接口未就绪 {{ state.missingRpcs.length }}
    </span>
    <span class="spacer"></span>
    <span class="meta">{{ state.status.text }}</span>
  </header>
</template>
