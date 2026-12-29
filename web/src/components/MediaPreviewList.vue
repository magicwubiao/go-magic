<template>
  <!-- 工具产出的媒体预览：图片缩略图、视频/音频播放器。
       地址统一走 read 票据（浏览器发不出 Authorization 头、本地路径也不能直接当 URL）。
       图片点击复用全局预览：ChatView 并排面板 / BotsView 弹窗。 -->
  <div v-if="media.length" class="media-preview-list">
    <template v-for="m in media" :key="m.path">
      <div v-if="m.kind === 'image'" class="media-preview-item">
        <img
          v-if="urls[m.path]"
          :src="urls[m.path]"
          :alt="m.name"
          :title="m.name"
          class="media-preview-thumb"
          loading="lazy"
          @click="openPreview(m)"
        />
        <span v-else class="media-preview-pending">{{ m.name }}</span>
      </div>
      <div v-else class="media-preview-item media-preview-player-wrap">
        <video
          v-if="m.kind === 'video' && urls[m.path]"
          :src="urls[m.path]"
          class="media-preview-player"
          controls
          preload="metadata"
        ></video>
        <audio
          v-else-if="m.kind === 'audio' && urls[m.path]"
          :src="urls[m.path]"
          class="media-preview-player"
          controls
          preload="metadata"
        ></audio>
        <span v-else class="media-preview-pending">{{ m.name }}</span>
        <span class="media-preview-name" :title="m.name">{{ m.name }}</span>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import { ref, watch } from 'vue'
import { usePreviewStore } from '@/stores/preview'
import { resolveMediaUrl, type MediaArtifact } from '@/utils/mediaPreview'

const props = defineProps<{
  media: MediaArtifact[]
}>()

const previewStore = usePreviewStore()
const urls = ref<Record<string, string>>({})

// 换 read 票据是异步的：按路径逐个签名，结果写回响应式映射。
// 票据本身在 resolveMediaUrl 里有缓存，流式重渲染不会重复请求。
watch(
  () => props.media.map((m) => m.path).join('\n'),
  async () => {
    for (const m of props.media) {
      if (urls.value[m.path]) continue
      try {
        const url = await resolveMediaUrl(m.path)
        urls.value = { ...urls.value, [m.path]: url }
      } catch {
        /* 文件不存在 / 签名失败：保留文件名占位，不阻塞卡片其余内容 */
      }
    }
  },
  { immediate: true },
)

function openPreview(m: MediaArtifact) {
  previewStore.open({ fsPath: m.path, name: m.name, typeName: m.name })
}
</script>

<style scoped>
.media-preview-list {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  gap: 8px;
}
.media-preview-item {
  min-width: 0;
  max-width: 100%;
}
.media-preview-thumb {
  display: block;
  max-width: 240px;
  max-height: 160px;
  border-radius: 5px;
  border: 1px solid #ececec;
  background: #fff;
  object-fit: contain;
  cursor: zoom-in;
}
.media-preview-player-wrap {
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.media-preview-player {
  display: block;
  max-width: min(100%, 360px);
  border-radius: 5px;
}
video.media-preview-player {
  max-height: 220px;
  background: #000;
}
audio.media-preview-player {
  height: 36px;
}
.media-preview-pending {
  font-size: 12px;
  color: #9ca3af;
  font-family: 'SF Mono', 'Consolas', monospace;
}
.media-preview-name {
  font-size: 11px;
  color: #9ca3af;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  max-width: 320px;
}

@media (prefers-color-scheme: dark) {
  .media-preview-thumb {
    background: #15161a;
    border-color: #2c2d31;
  }
  .media-preview-pending,
  .media-preview-name {
    color: #6b6e76;
  }
}
</style>
