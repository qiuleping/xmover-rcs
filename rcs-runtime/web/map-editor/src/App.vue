<script setup lang="ts">
// D16-2 入口骨架：本组件只确认前端构建链与 /ui/next/ 挂载可用，
// 不包含编辑器业务交互（选点、编辑命令、校验、发布）的实现。
import { ref } from 'vue'

const title = ref('RCS 地图编辑器')
const panels = ['地图树', '画布', '属性表单', '校验与路径', '发布'] as const
</script>

<template>
  <main class="shell">
    <header class="shell__header">
      <h1>{{ title }}</h1>
      <span class="shell__tag">Vue 3 + TypeScript + Vite · D16-2 骨架</span>
    </header>
    <section class="shell__body">
      <p class="shell__note">
        前端构建链与 <code>/ui/next/</code> 入口已就绪，地图编辑器业务面板将在后续迭代接入。
      </p>
      <ul class="shell__panels">
        <li v-for="panel in panels" :key="panel">{{ panel }}</li>
      </ul>
    </section>
  </main>
</template>
