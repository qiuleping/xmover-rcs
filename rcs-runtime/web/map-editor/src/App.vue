<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import AppHeader from './components/AppHeader.vue'
import MapTreePanel from './components/MapTreePanel.vue'
import MapCanvas from './components/MapCanvas.vue'
import PropertyPanel from './components/PropertyPanel.vue'
import ValidationPanel from './components/ValidationPanel.vue'
import RoutePreviewPanel from './components/RoutePreviewPanel.vue'
import ImportExportPanel from './components/ImportExportPanel.vue'
import ReleasePanel from './components/ReleasePanel.vue'
import {
  createDraft,
  currentDocument,
  currentDocumentId,
  currentDocumentReadOnly,
  isDirty,
  loadDraft,
  rebuildReadOnlyDocument,
  reloadAfterConflict,
  retrySaveOnServerRevision,
  state
} from './store/editor'

type TabKey = 'property' | 'validation' | 'route' | 'io' | 'release'

const tab = ref<TabKey>('property')
const tabs: Array<{ key: TabKey; label: string }> = [
  { key: 'property', label: '属性' },
  { key: 'validation', label: '校验' },
  { key: 'route', label: '路线预览' },
  { key: 'io', label: '导入导出' },
  { key: 'release', label: '发布与差异' }
]

const documentCount = computed(() => Object.keys(state.documents).length)
const errorCount = computed(() => state.issues.filter((i) => i.severity === 'ERROR').length)
const warningCount = computed(() => state.issues.filter((i) => i.severity === 'WARNING').length)

/** 首次进入：mock 模式每次建立演示草稿；HTTP 模式仅在已记住草稿且有令牌时加载。 */
onMounted(async () => {
  if (state.apiMode === 'mock') {
    await createDraft()
    return
  }
  if (state.apiMode === 'http' && state.draftId && state.token) {
    await loadDraft(state.draftId)
  }
})
</script>

<template>
  <div class="app-root">
    <AppHeader />
    <div v-if="state.readonly" class="readonly-bar">
      当前账号仅有 map.read 权限：可查看、校验与预览，保存/导入/发布已禁用（READ_ONLY）。
    </div>
    <div v-else-if="currentDocumentReadOnly()" class="readonly-bar doc-readonly">
      当前文档 <span class="mono">{{ currentDocumentId() }}</span> 为 READ_ONLY（含未知字段或被高版本写入），
      服务端禁止回写；可在新区块重建后再编辑。
      <button class="btn small" :disabled="state.loading" @click="rebuildReadOnlyDocument">
        在新区块重建
      </button>
    </div>
    <main class="workbench">
      <MapTreePanel class="panel left" />
      <MapCanvas class="panel center" />
      <section class="panel right">
        <nav class="tabs">
          <button
            v-for="item in tabs"
            :key="item.key"
            :class="{ active: tab === item.key }"
            @click="tab = item.key"
          >
            {{ item.label }}
            <span v-if="item.key === 'validation' && state.issues.length > 0" class="badge err">
              {{ errorCount }}/{{ warningCount }}
            </span>
          </button>
        </nav>
        <div class="tab-body">
          <PropertyPanel v-if="tab === 'property'" />
          <ValidationPanel v-else-if="tab === 'validation'" />
          <RoutePreviewPanel v-else-if="tab === 'route'" />
          <ImportExportPanel v-else-if="tab === 'io'" />
          <ReleasePanel v-else />
        </div>
      </section>
    </main>

    <div v-if="state.conflict" class="conflict-bar">
      <h4>草稿并发冲突（服务端修订 {{ state.conflict.currentDraftRevision }}）</h4>
      <p>
        {{ state.conflict.message }}。本地未提交的修改仍保留在画布中，请比较后选择处理方式；
        同对象同属性修改或删除对修改需要人工确认。
      </p>
      <div class="btn-row">
        <button class="btn" @click="reloadAfterConflict">放弃本地更改并载入服务器版本</button>
        <button class="btn primary" @click="retrySaveOnServerRevision">
          以服务器修订 {{ state.conflict.currentDraftRevision }} 重试保存
        </button>
      </div>
    </div>

    <footer class="app-footer">
      <span>地图 {{ documentCount }} 张 · {{ currentDocument()?.mapId || '未选择' }}</span>
      <span v-if="isDirty()"> · 有未保存修改</span>
      <span v-if="state.skippedDocuments.length > 0"> · 跳过非地图文档 {{ state.skippedDocuments.length }} 个</span>
      <span class="spacer"></span>
      <span>{{ state.status.text }}</span>
    </footer>
  </div>
</template>

<style scoped>
.app-root {
  height: 100%;
  display: flex;
  flex-direction: column;
  min-height: 0;
}

.app-footer {
  display: flex;
  gap: 4px;
  align-items: center;
  padding: 4px 12px;
  font-size: 11px;
  color: #475569;
  background: #f8fafc;
  border-top: 1px solid var(--line);
}

.app-footer .spacer {
  flex: 1;
}

.doc-readonly {
  display: flex;
  gap: 8px;
  align-items: center;
  flex-wrap: wrap;
}

.doc-readonly .mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}

.mode-select {
  background: #1e293b;
  color: #f8fafc;
  border: 1px solid #334155;
  border-radius: 5px;
  padding: 2px 4px;
  margin-left: 3px;
}

.app-header .sep {
  width: 1px;
  height: 18px;
  background: #334155;
}
</style>
