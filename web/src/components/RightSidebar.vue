<template>
  <!-- Mobile backdrop -->
  <div v-if="mobileVisible" class="right-sidebar-backdrop" @click="$emit('update:mobileVisible', false)"></div>
  <div class="right-sidebar" :class="{ collapsed: isCollapsed, 'mobile-visible': mobileVisible, 'mobile-hidden': isOverlay && !mobileVisible }" :style="!isCollapsed && !isOverlay ? { width: effectiveSidebarWidth + 'px' } : undefined">
    <!-- Resize handle (desktop only) -->
    <div
      v-if="!isCollapsed && !isOverlay"
      class="resize-handle"
      @mousedown="startResize"
      @dblclick="resetWidth"
      :title="t('sidebar.resizeHint')"
    ></div>
    <!-- Collapse toggle button (desktop only) -->
<n-button
      size="small"
      quaternary
      circle
      class="collapse-toggle"
      @click="isCollapsed = !isCollapsed"
      :title="isCollapsed ? t('sidebar.expand') : t('sidebar.collapse')"
    >
      <template #icon>
        <n-icon :component="isCollapsed ? ChevronForwardOutline : ChevronBackOutline" :size="16" />
      </template>
    </n-button>

    <!-- Main content -->
    <div class="sidebar-content" v-show="!isCollapsed">
      <!-- ============ Real-time Todo Panel (Top) ============ -->
      <div class="todo-panel" :class="{ collapsed: todosPanelCollapsed }">
        <div class="todo-panel-header" @click="todosPanelCollapsed = !todosPanelCollapsed">
          <div class="todo-panel-title">
            <n-icon :component="CheckmarkCircleOutline" :size="14" color="#2d8cf0" />
            <span class="todo-panel-title-text">{{ t('todos.title') }}</span>
            <span class="todo-panel-count" v-if="todosStore.activeTodos.length">
              {{ todosStore.activeTodos.length }}
            </span>
          </div>
          <div class="todo-panel-right" style="display: flex; align-items: center; gap: 4px;">
            <div @click.stop style="display: flex;">
              <n-button
                quaternary
                circle
                size="tiny"
                @click="loadTodos"
                :loading="todosStore.loading"
                :title="t('common.refresh')"
              >
                <template #icon><n-icon :component="RefreshOutline" :size="12" /></template>
              </n-button>
            </div>
            <n-icon
              class="todo-panel-collapse-icon"
              :component="todosPanelCollapsed ? ChevronForwardOutline : ChevronDownOutline"
              :size="12"
              color="#888"
            />
          </div>
        </div>

        <div v-if="!todosPanelCollapsed" class="todo-panel-body">
          <div class="todo-list-wrap" v-if="todosStore.loading && !todosStore.todos.length">
            <n-spin size="small" style="padding: 12px; display: block; text-align: center;" />
          </div>
          <div v-else class="todo-list-wrap">
            <div class="todo-list">
              <div
                v-for="todo in todosStore.activeTodos"
                :key="todo.id"
                class="todo-item"
                :class="[`priority-${todo.priority}`, { done: todo.status === 'completed' }]"
              >
                <span
                  class="todo-check"
                  :class="{ checked: todo.status === 'completed' }"
                  :title="todo.status === 'completed' ? t('todos.statusCompleted') : t('todos.statusPending')"
                >
                  <n-icon v-if="todo.status === 'completed'" :component="CheckmarkCircleOutline" :size="14" color="#3a8a3a" />
                  <n-icon v-else :component="CheckboxOutline" :size="14" color="#aaa" />
                </span>
                <div class="todo-info">
                  <span class="todo-title" :title="todo.title + (todo.description ? '\n' + todo.description : '')">{{ todo.title || t('todos.untitled') }}</span>
                  <span v-if="todo.status !== 'completed'" class="todo-priority-dot" :style="{ background: priorityColor(todo.priority) }" :title="priorityLabel(todo.priority)"></span>
                </div>
                <n-popconfirm @positive-click="removeTodo(todo.id)">
                  <template #trigger>
                    <n-button
                      class="todo-delete"
                      size="tiny"
                      quaternary
                      circle
                      type="error"
                      :title="t('common.delete')"
                      @click.stop
                    >
                      <template #icon>
                        <n-icon :component="TrashOutline" :size="12" />
                      </template>
                    </n-button>
                  </template>
                  {{ t('common.confirmDelete') }}
                </n-popconfirm>
              </div>
            </div>

            <div v-if="!todosStore.todos.length && !todosStore.loading" class="todo-empty">
              {{ t('todos.noTodos') }}
            </div>
          </div>
        </div>
      </div>

      <!-- Tab navigation -->
      <div class="sidebar-tabs">
        <div 
          class="tab-item" 
          :class="{ active: activeTab === 'goals' }"
          @click="activeTab = 'goals'"
        >
          <n-icon :component="FlagOutline" :size="14" />
          <span>{{ t('goals.title') }}</span>
        </div>
        <div
          class="tab-item"
          :class="{ active: activeTab === 'files' }"
          @click="activeTab = 'files'"
        >
          <n-icon :component="FolderOpenOutline" :size="14" />
          <span>{{ t('chat.files') }}</span>
        </div>
        <div
          class="tab-item"
          :class="{ active: activeTab === 'terminal' }"
          @click="activeTab = 'terminal'"
        >
          <n-icon :component="TerminalOutline" :size="14" />
          <span>{{ t('chat.terminal') }}</span>
        </div>
      </div>

      <!-- Terminal Tab -->
      <div v-if="activeTab === 'terminal'" class="tab-content terminal-tab term-light">
        <div class="tab-header terminal-header">
          <div class="terminal-header-left">
            <n-icon :component="TerminalOutline" :size="15" color="#18a058" />
            <n-text strong style="font-size: 12px;">{{ t('chat.terminal') }}</n-text>
            <span class="terminal-cwd-chip" :title="termCwd">{{ termCwdShort }}</span>
          </div>
          <n-space :size="2" align="center">
            <n-button size="tiny" quaternary :title="t('chat.terminalClear')" @click="termLines = []">
              <template #icon><n-icon :component="RefreshOutline" :size="14" /></template>
            </n-button>
            <n-button size="tiny" quaternary :title="t('chat.terminalRestart')" @click="restartTerminal" :loading="termCreating">
              <template #icon><n-icon :component="PowerOutline" :size="14" /></template>
            </n-button>
          </n-space>
        </div>
        <div class="terminal-output" ref="termOutputRef">
          <div v-if="!termSessionId && !termCreating" class="terminal-empty">
            <n-icon :component="TerminalOutline" :size="28" :depth="3" style="opacity: 0.35;" />
            <n-text depth="3" style="font-size: 12px; margin-top: 8px;">{{ t('chat.terminalEmpty') }}</n-text>
            <n-button size="tiny" style="margin-top: 8px;" @click="ensureTerminal">{{ t('chat.terminalStart') }}</n-button>
          </div>
          <template v-else>
            <div v-for="(line, i) in termLines" :key="i" class="terminal-line" :class="line.kind">
              <template v-if="line.kind === 'cmd'">
                <span class="terminal-prompt-arrow">❯</span>
                <span class="terminal-text">{{ line.text }}</span>
              </template>
              <span v-else-if="line.kind === 'status'" class="terminal-text terminal-status status-bad">{{ line.text }}</span>
              <span v-else class="terminal-text">{{ line.text }}</span>
            </div>
            <div v-if="termRunning" class="terminal-line running">
              <!-- 终端风格的忙碌指示：Braille 转轮字符动画，与等宽字体输出一致。
                   原来的圆形 n-spin 是 UI 控件语言，混在纯文本终端里很违和。 -->
              <span class="terminal-spinner">{{ termSpinnerChar }}</span>
              <span class="terminal-text terminal-spinner-label">{{ t('chat.terminalRunning') }}</span>
            </div>
          </template>
        </div>
        <div class="terminal-input-row" v-if="termSessionId">
          <span class="terminal-prompt-arrow terminal-prompt-static">❯</span>
          <input
            ref="termInputRef"
            v-model="termInput"
            class="terminal-input"
            :disabled="termRunning"
            :placeholder="t('chat.terminalPlaceholder')"
            @keyup.enter="runTerminalCommand"
            @keydown.up.prevent="termHistoryNav(1)"
            @keydown.down.prevent="termHistoryNav(-1)"
            spellcheck="false"
          />
        </div>
      </div>

      <!-- Goals Tab -->
      <div v-if="activeTab === 'goals'" class="tab-content">
        <!-- Header -->
        <div class="tab-header">
          <n-space align="center">
            <n-icon :component="FlagOutline" :size="16" color="#2080f0" />
            <n-text strong>{{ t('goals.title') }}</n-text>
          </n-space>
          <n-space :size="2">
            <n-button
              size="tiny"
              quaternary
              :loading="refreshingGoals"
              :title="t('common.refresh')"
              @click="refreshGoals"
            >
              <template #icon><n-icon :component="RefreshOutline" :size="14" /></template>
            </n-button>
            <n-button size="tiny" quaternary :title="t('goals.newGoal')" @click="openNewGoal">
              <template #icon><n-icon :component="AddOutline" :size="14" /></template>
            </n-button>
          </n-space>
        </div>

        <!-- Goal list -->
        <div class="goal-list">
          <n-empty v-if="!activeGoals.length" :description="t('goals.noGoals')" size="small" />
          
          <div 
            v-for="goal in activeGoals" 
            :key="goal.id" 
            class="goal-card"
            :class="{ active: currentGoal?.id === goal.id }"
          >
            <!-- Goal header -->
            <div class="goal-card-header" @click="selectGoal(goal)">
              <n-space align="center" justify="space-between" style="width: 100%;">
                <n-text strong style="font-size: 14px; overflow: hidden; text-overflow: ellipsis; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; word-break: break-all;">
                  {{ goal.title }}
                </n-text>
              </n-space>
            </div>

            <!-- Goal details -->
            <n-collapse-transition>
              <div v-if="expandedGoals.includes(goal.id)" class="goal-card-details">
                <!-- Description -->
                <n-text v-if="goal.description && goal.description !== goal.title" depth="3" style="font-size: 12px; display: block; margin-bottom: 8px;">
                  {{ goal.description }}
                </n-text>

                <!-- Progress -->
                <div class="goal-progress">
                  <n-progress
                    type="line"
                    :percentage="goal.progress"
                    :status="goal.progress === 100 ? 'success' : 'default'"
                    :show-indicator="false"
                    :height="6"
                  />
                  <n-text style="font-size: 11px; margin-top: 4px; display: block;">{{ goal.progress }}%</n-text>
                </div>

                <!-- Quick progress buttons -->
                <n-space :size="4" style="margin-top: 8px;" align="center">
                  <n-button v-if="goal.status === 'active'" size="tiny" @click.stop="quickUpdate(goal, 25)">25%</n-button>
                  <n-button v-if="goal.status === 'active'" size="tiny" @click.stop="quickUpdate(goal, 50)">50%</n-button>
                  <n-button v-if="goal.status === 'active'" size="tiny" @click.stop="quickUpdate(goal, 75)">75%</n-button>
                  <n-button v-if="goal.status === 'active'" size="tiny" type="success" @click.stop="completeGoal(goal)">
                    {{ t('goals.complete') }}
                  </n-button>
                </n-space>

                <!-- Linked sessions -->
                <div class="linked-sessions">
                  <n-space align="center" :size="4" style="margin-bottom: 4px;">
                    <n-icon :component="ChatbubblesOutline" :size="12" />
                    <n-text depth="3" style="font-size: 11px;">
                      {{ t('goals.linkedSessions') }}: {{ goalSessions[goal.id]?.length || goal.session_ids?.length || 0 }}
                    </n-text>
                  </n-space>
                  
                  <div v-if="sessionLoading[goal.id]" style="padding: 4px;">
                    <n-spin size="small" />
                  </div>
                  <div v-else-if="goalSessions[goal.id]?.length" class="session-items">
                    <div 
                      v-for="session in goalSessions[goal.id]" 
                      :key="session.id" 
                      class="session-item"
                      @click.stop="goToSession(session.id)"
                    >
                      <n-text style="font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; display: block;">
                        {{ session.title }}
                      </n-text>
                      <n-text depth="3" style="font-size: 10px;">{{ formatTime(session.updated_at) }}</n-text>
                    </div>
                  </div>
                  <div v-else class="session-items">
                    <n-text depth="3" style="font-size: 11px;">{{ t('goals.noLinkedSessions') }}</n-text>
                  </div>

                  <!-- Link current session button -->
                  <div v-if="sessionId && !goal.session_ids?.includes(sessionId)" style="margin-top: 8px;">
                    <n-button size="tiny" type="primary" @click.stop="linkCurrentSession(goal)">
                      {{ t('goals.linkSession') }}
                    </n-button>
                  </div>
                </div>

                <!-- Actions -->
                <n-space justify="end" :size="4" style="margin-top: 8px; padding-top: 8px; border-top: 1px solid #f0f0f0;">
                  <n-button size="tiny" text @click.stop="goToGoalsPage">
                    {{ t('goals.details') }}
                  </n-button>
                  <n-button v-if="currentGoal?.id === goal.id && sessionId && goal.session_ids?.includes(sessionId)" size="tiny" text type="error" @click.stop="unlinkSession(goal)">
                    {{ t('goals.unlinkGoal') }}
                  </n-button>
                </n-space>
              </div>
            </n-collapse-transition>

            <!-- Toggle button -->
            <n-button 
              size="tiny" 
              quaternary 
              circle 
              class="expand-toggle"
              @click="toggleExpand(goal.id)"
              :title="expandedGoals.includes(goal.id) ? t('goals.collapse') : t('goals.expand')"
              :aria-label="expandedGoals.includes(goal.id) ? t('goals.collapse') : t('goals.expand')"
            >
              <template #icon>
                <n-icon 
                  :component="expandedGoals.includes(goal.id) ? ChevronDownOutline : ChevronForwardOutline" 
                  :size="12" 
                />
              </template>
            </n-button>
          </div>
        </div>
      </div>

      <!-- Files Tab - Full File Manager -->
      <div v-if="activeTab === 'files'" class="tab-content">
        <!-- Header with actions -->
        <div class="tab-header">
          <n-space align="center">
            <n-icon :component="FolderOpenOutline" :size="16" color="#18a058" />
            <n-text strong>{{ t('chat.files') }}</n-text>
          </n-space>
          <n-space :size="4">
            <n-button size="tiny" quaternary @click="loadFiles(dirCurrentPath)" :title="t('chat.refresh')">
              <template #icon><n-icon :component="RefreshOutline" :size="14" /></template>
            </n-button>
            <n-dropdown trigger="click" :options="moreActions" @select="handleMoreAction">
              <n-button size="tiny" quaternary :title="t('common.more')">
                <template #icon><n-icon :component="EllipsisVerticalOutline" :size="14" /></template>
              </n-button>
            </n-dropdown>
          </n-space>
        </div>

        <!-- Breadcrumb navigation -->
        <div class="files-breadcrumb">
          <n-button
            size="tiny"
            quaternary
            @click="navigateDir('')"
            class="breadcrumb-item"
            :title="t('chat.goRoot')"
          >
            <template #icon><n-icon :component="HomeOutline" :size="13" /></template>
          </n-button>
          <n-icon v-if="dirCurrentPath" :component="ChevronForwardOutline" :size="12" depth="3" class="breadcrumb-sep" />
          <n-text v-if="dirCurrentPath" class="breadcrumb-path" :title="dirCurrentPath">{{ dirCurrentPath }}</n-text>
        </div>

        <!-- Sort header -->
        <div class="files-sort-header">
          <n-button
            size="tiny"
            quaternary
            :class="{ 'sort-active': fileSortKey === 'name' }"
            @click="toggleSort('name')"
          >
            {{ t('chat.sortName') }}
            <n-icon v-if="fileSortKey === 'name'" :component="fileSortOrder === 'asc' ? ChevronUpOutline : ChevronDownOutline" :size="12" />
          </n-button>
          <n-button
            size="tiny"
            quaternary
            :class="{ 'sort-active': fileSortKey === 'size' }"
            @click="toggleSort('size')"
          >
            {{ t('chat.sortSize') }}
            <n-icon v-if="fileSortKey === 'size'" :component="fileSortOrder === 'asc' ? ChevronUpOutline : ChevronDownOutline" :size="12" />
          </n-button>
          <n-button
            size="tiny"
            quaternary
            :class="{ 'sort-active': fileSortKey === 'time' }"
            @click="toggleSort('time')"
          >
            {{ t('chat.sortTime') }}
            <n-icon v-if="fileSortKey === 'time'" :component="fileSortOrder === 'asc' ? ChevronUpOutline : ChevronDownOutline" :size="12" />
          </n-button>
        </div>

        <!-- New folder/file input -->
        <div v-if="showNewFolderInput || showNewFileInput" class="files-new-input">
          <n-input
            v-model:value="newItemName"
            size="small"
            :placeholder="showNewFolderInput ? t('chat.newFolder') : t('chat.newFile')"
            @keyup.enter="createNewItem"
            @blur="cancelNewItem"
            ref="newItemInputRef"
          />
        </div>

        <!-- File tree -->
        <div
          class="files-tree"
          @dragover.prevent="onDragOver"
          @dragleave.prevent="onDragLeave"
          @drop.prevent="onDrop"
          :class="{ 'drag-over': isDragOver }"
        >
          <div v-if="filesLoading" class="files-loading">
            <n-spin size="small" />
          </div>
          <template v-else>
            <!-- Parent directory entry (..) -->
            <div
              v-if="showParentDir"
              class="file-tree-item parent-dir-item"
              title=".."
              @click="navigateDir(dirParent)"
            >
              <n-icon size="16" color="#18a058">
                <FolderOutline />
              </n-icon>
              <span class="file-name">..</span>
            </div>
            <div v-if="fsEntries.length === 0" class="files-empty">
              <n-text depth="3" style="font-size: 12px;">{{ t('chat.filesEmpty') }}</n-text>
            </div>
            <div
              v-for="entry in sortedFsEntries"
              :key="entry.path"
              class="file-tree-item"
              :class="{ 'is-dir': entry.is_dir, 'is-hidden': entry.hidden }"
              @click="handleFileClick(entry)"
              @contextmenu.prevent="openFileContextMenu($event, entry)"
            >
              <n-icon size="16" :color="entry.is_dir ? '#18a058' : '#666'">
                <component :is="entry.is_dir ? FolderOutline : DocumentTextOutline" />
              </n-icon>
              <span class="file-name">{{ entry.name }}</span>
              <span v-if="!entry.is_dir" class="file-size">{{ formatSize(entry.size) }}</span>
              <div class="file-actions" @click.stop>
                <n-dropdown
                  trigger="click"
                  :options="getFileActions(entry)"
                  @select="(key: string) => handleFileAction(key, entry)"
                >
                  <n-button size="tiny" quaternary circle :title="t('chat.moreActions')" :aria-label="t('chat.moreActions')">
                    <template #icon><n-icon :component="EllipsisHorizontalOutline" :size="14" /></template>
                  </n-button>
                </n-dropdown>
              </div>
            </div>
          </template>
          <div v-if="isDragOver" class="drag-overlay">
            <n-icon :component="CloudUploadOutline" :size="32" color="#18a058" />
            <n-text depth="2" style="font-size: 13px;">{{ t('chat.dropToUpload') }}</n-text>
          </div>
        </div>
        <input
          ref="uploadInputRef"
          type="file"
          multiple
          style="display: none;"
          @change="handleUploadChange"
        />
        <!-- 右键上下文菜单：滚轮滚动时行在鼠标下方移动，hover 出现的行尾「…」
             小按钮点不准（mousedown/mouseup 落到不同行上，click 被吞）。右键
             整行任意位置不依赖 hover、不需要瞄准小目标。trigger=manual + x/y
             手动定位，选项复用 getFileActions，与行尾下拉完全一致。 -->
        <n-dropdown
          trigger="manual"
          placement="bottom-start"
          :show="ctxMenuShow"
          :x="ctxMenuX"
          :y="ctxMenuY"
          :options="ctxOptions"
          @select="onCtxSelect"
          @clickoutside="ctxMenuShow = false"
        >
          <span style="display: none;"></span>
        </n-dropdown>
      </div>
    </div>

    <!-- Collapsed indicator -->
    <div v-if="isCollapsed" class="collapsed-indicator">
      <n-icon :component="collapsedIcon" :size="20" :color="collapsedColor" />
      <n-text style="font-size: 10px; writing-mode: vertical-rl; margin-top: 4px;">
        {{ collapsedLabel }}
      </n-text>
    </div>

    <!-- New goal modal -->
    <n-modal v-model:show="showNewGoalModal" :title="t('goals.newGoal')">
      <n-card style="width: 400px; max-width: 96vw;">
        <n-form>
          <n-form-item :label="t('goals.goalTitle')">
            <n-input v-model:value="newGoalForm.title" :placeholder="t('goals.goalTitle')" />
          </n-form-item>
          <n-form-item :label="t('goals.goalDescription')">
            <n-input v-model:value="newGoalForm.description" type="textarea" :rows="3" :placeholder="t('goals.goalDescription')" />
          </n-form-item>
        </n-form>
        <template #footer>
          <n-space justify="end">
            <n-button @click="showNewGoalModal = false">{{ t('common.cancel') }}</n-button>
            <n-button type="primary" @click="createGoal" :loading="creating">{{ t('common.create') }}</n-button>
          </n-space>
        </template>
      </n-card>
    </n-modal>

    <!-- Rename modal -->
    <n-modal v-model:show="showRenameModal" :title="t('chat.rename')" preset="dialog">
      <n-input v-model:value="renameNewName" :placeholder="t('chat.rename')" @keyup.enter="confirmRename" />
      <template #action>
        <n-space justify="end">
          <n-button @click="showRenameModal = false">{{ t('common.cancel') }}</n-button>
          <n-button type="primary" @click="confirmRename">{{ t('common.confirm') }}</n-button>
        </n-space>
      </template>
    </n-modal>

    <!-- Delete modal -->
    <n-modal v-model:show="showDeleteModal" :title="t('chat.delete')" preset="dialog">
      <n-text>{{ t('chat.confirmDelete', { name: deleteTarget?.name || '' }) }}</n-text>
      <template #action>
        <n-space justify="end">
          <n-button @click="showDeleteModal = false">{{ t('common.cancel') }}</n-button>
          <n-button type="error" @click="confirmDelete">{{ t('chat.delete') }}</n-button>
        </n-space>
      </template>
    </n-modal>

    <!-- 文件预览不再自带弹窗：统一塞进全局 previewStore，由 ChatView 渲染成
         对话区右侧的并排面板（预览时对话照常可用）。 -->
  </div>
</template>

<script setup lang="ts">
import { ref, reactive, computed, onMounted, onUnmounted, watch, nextTick, h } from 'vue'
import { useRouter } from 'vue-router'
import { useMessage, NIcon } from 'naive-ui'
import { NButton, NCard, NCollapseTransition, NDropdown, NEmpty, NForm, NFormItem, NInput, NModal, NPopconfirm, NProgress, NSpace, NSpin, NText } from 'naive-ui'
import { 
  FlagOutline,
  AddOutline,
  ChevronBackOutline,
  ChevronForwardOutline,
  ChevronDownOutline,
  ChevronUpOutline,
  ChatbubblesOutline,
  FolderOpenOutline,
  FolderOutline,
  FileTrayOutline,
  DocumentTextOutline,
  DownloadOutline,
  EllipsisHorizontalOutline,
  PencilOutline,
  TrashOutline,
  RefreshOutline,
  CheckmarkCircleOutline,
  CheckboxOutline,
  EyeOutline,
  CloudUploadOutline,
  EllipsisVerticalOutline,
  HomeOutline,
  TerminalOutline,
  PowerOutline,
} from '@vicons/ionicons5'
import { useI18n } from 'vue-i18n'
import { useGoalsStore } from '@/stores/goals'
import { useChatStore } from '@/stores/chat'
import { useConfigStore } from '@/stores/config'
import { useTodosStore } from '@/stores/todos'
import type { Goal } from '@/api/goals'
import { getGoalSessions } from '@/api/goals'
import * as sessionsApi from '@/api/sessions'

// 文件预览（含高亮）已抽为公共组件 FilePreviewPanel；右栏只往
// previewStore 里塞目标，面板由 ChatView 并排渲染
import { usePreviewStore } from '@/stores/preview'
import * as terminalApi from '@/api/terminal'

const props = defineProps<{
  mobileVisible?: boolean
}>()

const emit = defineEmits<{
  (e: 'update:mobileVisible', value: boolean): void
}>()

const { t } = useI18n()
const router = useRouter()
const message = useMessage()

const goalsStore = useGoalsStore()
const chatStore = useChatStore()
const configStore = useConfigStore()
const todosStore = useTodosStore()

// 窄窗口判定：<=900px 时右栏不再占布局宽度，改成从右侧滑出的抽屉浮层。
// 原因：桌面壳最小窗口宽 800px，左侧导航(180) + 会话栏(180) + 对话区最小宽(280)
// 已经 640，右栏再占 220 就必然把对话区压到 200 出头 —— 输入框工具栏（模型下拉
// 最小 160 + 按钮）反而会溢出到面板上，看起来就是"内容被遮挡"。抽屉浮层下
// 对话区独占剩余宽度，展开时盖在对话之上、点空白处收回，不挤压任何一列。
const OVERLAY_BREAKPOINT = 900
const isOverlay = ref(window.innerWidth <= OVERLAY_BREAKPOINT)

function handleResize() {
  isOverlay.value = window.innerWidth <= OVERLAY_BREAKPOINT
}

watch(isOverlay, (overlay) => {
  if (!overlay) {
    // 回到宽窗口：抽屉态关闭，恢复成常驻的折叠竖条
    emit('update:mobileVisible', false)
    isCollapsed.value = true
  }
})

onMounted(() => {
  window.addEventListener('resize', handleResize)
})

onUnmounted(() => {
  window.removeEventListener('resize', handleResize)
})

// ===== Real-time Todo Panel (read-only display) =====
const todosPanelCollapsed = ref(false)

function loadTodos() {
  todosStore.loadTodos({
    sort: 'priority_desc',
    session_id: chatStore.activeSessionId || undefined,
  })
}
function priorityLabel(p: string): string {
  return ({ high: t('todos.priorityHigh'), medium: t('todos.priorityMedium'), low: t('todos.priorityLow') } as any)[p] || p
}
function priorityColor(p: string): string {
  return ({ high: '#e44234', medium: '#f0a020', low: '#6a9955' } as any)[p] || '#999'
}

async function removeTodo(id: string) {
  try {
    await todosStore.deleteTodo(id)
    message.success(t('todos.deleted'))
  } catch (e) {
    console.error('Failed to delete todo:', e)
    message.error(t('common.error'))
  }
}

const isCollapsed = ref(true)
const activeTab = ref<'goals' | 'files' | 'terminal'>('goals')

// ===== Sidebar resize (desktop only) =====
const SIDEBAR_WIDTH_KEY = 'right_sidebar_width'
const SIDEBAR_WIDTH_MIN = 220
const SIDEBAR_WIDTH_MAX = 640
const SIDEBAR_WIDTH_DEFAULT = 280

function loadSidebarWidth(): number {
  const raw = parseInt(localStorage.getItem(SIDEBAR_WIDTH_KEY) || '', 10)
  if (!Number.isFinite(raw)) return SIDEBAR_WIDTH_DEFAULT
  return Math.min(SIDEBAR_WIDTH_MAX, Math.max(SIDEBAR_WIDTH_MIN, raw))
}

const sidebarWidth = ref(loadSidebarWidth())

// 视口可用宽度钳制：侧栏自身 flex-shrink: 0，展开时会把左侧两列（外层导航 +
// 会话栏）和对话区一起往右顶；一旦总和超过窗口宽度就整页横向溢出，
// 右栏自己被推到视口外、底部状态栏被挤出可视区。
// 所以要保住的是「左侧两列 + 对话区最小宽 + 本侧栏 ≤ 窗口宽度」这条不等式。
// 下面的最小宽与断点和 ChatView 里 .chat-main 的 min-width 保持一致。
const CHAT_MIN_WIDTH = 360
const CHAT_MIN_WIDTH_COMPACT = 320 // <=1100px
const CHAT_MIN_WIDTH_NARROW = 280 // <=900px
const SIDEBAR_EDGE_ALLOWANCE = 2 // 左边框 + resize 热区余量
// 空间实在不够时的下限：宁可让侧栏比用户拖出来的宽度更窄，也不许溢出视口。
// 取 140 而不是 220，是为了让 800px 最小窗口下「导航 180 + 会话 180 + 对话 280 +
// 侧栏 158」仍能凑进一行；低于这个宽度的窗口桌面壳不会出现（MIN_WINDOW_WIDTH=800）。
const SIDEBAR_MIN_EFFECTIVE = 140
const windowWidth = ref(window.innerWidth)

// 左侧两列的实宽（外层导航 + 会话栏）：导航会随窗口在 220/180/64 之间变，
// 会话栏在窄窗口也收窄，写死常数迟早对不上，直接量 DOM。
const leftColumnsWidth = ref(0)
function measureLeftColumns() {
  const sider = document.querySelector('.n-layout-sider') as HTMLElement | null
  const session = document.querySelector('.session-sidebar') as HTMLElement | null
  leftColumnsWidth.value = (sider?.offsetWidth || 0) + (session?.offsetWidth || 0)
}

function handleWindowWidthResize() {
  windowWidth.value = window.innerWidth
  // 媒体查询驱动的列宽在 resize 之后才生效，但 resize 事件回调时布局已重排，
  // 这里量到的是新宽度。
  measureLeftColumns()
}

onMounted(() => {
  measureLeftColumns()
  // 首帧测量时布局可能还没结算（导航宽度由组件决定），下一帧再量一次兜底。
  nextTick(measureLeftColumns)
  window.addEventListener('resize', handleWindowWidthResize)
})

onUnmounted(() => {
  window.removeEventListener('resize', handleWindowWidthResize)
})

const chatMinWidth = computed(() => {
  if (windowWidth.value <= 900) return CHAT_MIN_WIDTH_NARROW
  if (windowWidth.value <= 1100) return CHAT_MIN_WIDTH_COMPACT
  return CHAT_MIN_WIDTH
})

const maxSidebarWidth = computed(() => {
  const budget = windowWidth.value - leftColumnsWidth.value - chatMinWidth.value - SIDEBAR_EDGE_ALLOWANCE
  return Math.max(SIDEBAR_MIN_EFFECTIVE, Math.min(SIDEBAR_WIDTH_MAX, budget))
})
const effectiveSidebarWidth = computed(() => Math.min(sidebarWidth.value, maxSidebarWidth.value))

let resizing = false
function startResize(e: MouseEvent) {
  e.preventDefault()
  resizing = true
  document.body.style.cursor = 'col-resize'
  document.body.style.userSelect = 'none'
  const onMove = (ev: MouseEvent) => {
    if (!resizing) return
    // 侧栏在右侧：向左拖 = 变宽。ev.clientX 到窗口右缘的距离即目标宽度。
    const target = window.innerWidth - ev.clientX
    sidebarWidth.value = Math.min(SIDEBAR_WIDTH_MAX, Math.max(SIDEBAR_WIDTH_MIN, target))
  }
  const onUp = () => {
    resizing = false
    document.body.style.cursor = ''
    document.body.style.userSelect = ''
    localStorage.setItem(SIDEBAR_WIDTH_KEY, String(sidebarWidth.value))
    document.removeEventListener('mousemove', onMove)
    document.removeEventListener('mouseup', onUp)
  }
  document.addEventListener('mousemove', onMove)
  document.addEventListener('mouseup', onUp)
}

function resetWidth() {
  sidebarWidth.value = SIDEBAR_WIDTH_DEFAULT
  localStorage.removeItem(SIDEBAR_WIDTH_KEY)
}

const collapsedIcon = computed(() =>
  activeTab.value === 'goals' ? FlagOutline : activeTab.value === 'terminal' ? TerminalOutline : FolderOpenOutline
)
const collapsedColor = computed(() =>
  activeTab.value === 'goals' ? '#2080f0' : activeTab.value === 'terminal' ? '#555' : '#18a058'
)
const collapsedLabel = computed(() =>
  activeTab.value === 'goals' ? t('goals.title') : activeTab.value === 'terminal' ? t('chat.terminal') : t('chat.files')
)

// ===== Terminal tab =====
interface TermLine {
  kind: 'cmd' | 'out' | 'err' | 'status'
  text: string
}
// 终端固定使用明亮主题（此前提供过明暗切换，按需求移除）。

// 终端头部 cwd 徽标：只显示最后一段路径，完整路径放 title。
const termCwdShort = computed(() => {
  if (!termCwd.value) return ''
  const parts = termCwd.value.replace(/[\\/]+$/, '').split(/[\\/]/)
  return parts[parts.length - 1] || termCwd.value
})

// 去掉程序输出里的 ANSI 转义序列（无 PTY 时部分程序仍会输出颜色码，
// 原样显示会出现 "ESC[32m" 之类的噪声）。
function stripAnsi(s: string): string {
  // eslint-disable-next-line no-control-regex
  return s.replace(/\x1b\[[0-9;]*[A-Za-z]/g, '').replace(/\x1b\][^\x07]*\x07/g, '')
}

const termSessionId = ref('')
const termCwd = ref('')
const termInput = ref('')
const termLines = ref<TermLine[]>([])
const termRunning = ref(false)
// 终端风格转轮：Braille 点阵字符序列，每 80ms 前进一步，仅在命令执行期间走
const TERM_SPINNER_FRAMES = ['⠋', '⠙', '⠹', '⠸', '⠼', '⠴', '⠦', '⠧', '⠇', '⠏']
const termSpinIdx = ref(0)
const termSpinnerChar = computed(() => TERM_SPINNER_FRAMES[termSpinIdx.value % TERM_SPINNER_FRAMES.length])
let termSpinTimer: ReturnType<typeof setInterval> | null = null

watch(termRunning, (running) => {
  if (running && !termSpinTimer) {
    termSpinTimer = setInterval(() => { termSpinIdx.value++ }, 80)
  } else if (!running && termSpinTimer) {
    clearInterval(termSpinTimer)
    termSpinTimer = null
    termSpinIdx.value = 0
  }
})

const termCreating = ref(false)
const termHistory = ref<string[]>([])
const termHistoryIdx = ref(-1)
const termOutputRef = ref<HTMLElement | null>(null)
const termInputRef = ref<HTMLInputElement | null>(null)

watch(activeTab, async (tab) => {
  if (tab === 'terminal' && !termSessionId.value) {
    await ensureTerminal()
  }
  if (tab === 'terminal') {
    nextTick(() => termInputRef.value?.focus())
  }
})

watch(() => chatStore.activeSessionId, () => {
  // 切会话 = 切工作目录，旧终端的 cwd 不再适用，重开。
  if (termSessionId.value) void restartTerminal()
})

onUnmounted(() => {
  if (termSpinTimer) {
    clearInterval(termSpinTimer)
    termSpinTimer = null
  }
  if (termSessionId.value) {
    void terminalApi.closeTerminal(termSessionId.value).catch(() => {})
  }
})

async function ensureTerminal() {
  if (termSessionId.value || termCreating.value) return
  termCreating.value = true
  try {
    const s = await terminalApi.createTerminal(chatStore.activeSessionId || undefined)
    termSessionId.value = s.id
    termCwd.value = s.cwd
  } catch (e: any) {
    message.error(e?.message || t('chat.terminalStartFailed'))
  } finally {
    termCreating.value = false
  }
}

async function restartTerminal() {
  if (termSessionId.value) {
    const old = termSessionId.value
    termSessionId.value = ''
    void terminalApi.closeTerminal(old).catch(() => {})
  }
  termLines.value = []
  await ensureTerminal()
  nextTick(() => termInputRef.value?.focus())
}

function scrollTermBottom() {
  nextTick(() => {
    const el = termOutputRef.value
    if (el) el.scrollTop = el.scrollHeight
  })
}

function termHistoryNav(dir: number) {
  if (!termHistory.value.length) return
  // dir=1 -> 上一条（更早），dir=-1 -> 下一条（更新）
  let idx = termHistoryIdx.value
  if (dir > 0) {
    idx = idx < 0 ? termHistory.value.length - 1 : Math.max(0, idx - 1)
  } else {
    idx = idx < 0 ? -1 : idx + 1
    if (idx >= termHistory.value.length) {
      termHistoryIdx.value = -1
      termInput.value = ''
      return
    }
  }
  termHistoryIdx.value = idx
  termInput.value = termHistory.value[idx] || ''
}

async function runTerminalCommand() {
  const cmd = termInput.value.trim()
  if (!cmd || !termSessionId.value || termRunning.value) return
  termInput.value = ''
  termHistoryIdx.value = -1
  if (termHistory.value[termHistory.value.length - 1] !== cmd) {
    termHistory.value.push(cmd)
    if (termHistory.value.length > 100) termHistory.value.shift()
  }
  termLines.value.push({ kind: 'cmd', text: cmd })
  scrollTermBottom()
  termRunning.value = true
  try {
    const res = await terminalApi.execTerminal(termSessionId.value, cmd)
    const out = stripAnsi(res.output || '').replace(/\r\n/g, '\n')
    for (const line of out.split('\n')) {
      termLines.value.push({ kind: 'out', text: line })
    }
    // 成功不再追加任何状态行——真实终端里命令成功就是安静地返回，
    // 「✓ 1315ms」这类徽标是聊天 UI 的语言。失败仍保留红色 exit 码行，
    // 因为非零退出在终端里也是用户需要主动排查的信息。
    if (res.exit_code !== 0) {
      termLines.value.push({ kind: 'status', text: `✗ exit ${res.exit_code}` })
    }
    if (res.cwd) termCwd.value = res.cwd
  } catch (e: any) {
    termLines.value.push({ kind: 'err', text: e?.message || t('chat.terminalExecFailed') })
  } finally {
    termRunning.value = false
    scrollTermBottom()
    nextTick(() => termInputRef.value?.focus())
  }
}
const expandedGoals = ref<string[]>([])
const goalSessions = ref<Record<string, any[]>>({})
const sessionLoading = ref<Record<string, boolean>>({})
// refreshingGoals 只描述「用户手动点刷新」这一次请求，
// 不复用 goalsStore.loading —— 否则其他页面触发的加载也会让这个按钮转圈。
const refreshingGoals = ref(false)

const showNewGoalModal = ref(false)
const creating = ref(false)
const newGoalForm = reactive({
  title: '',
  description: '',
})

// File manager state
const dirCurrentPath = ref('')
const isDownloading = ref(false)
const showHiddenFiles = ref(false)
const fsEntries = ref<sessionsApi.FSEntry[]>([])
const filesLoading = ref(false)
const showNewFolderInput = ref(false)
const showNewFileInput = ref(false)
const newItemName = ref('')
const newItemInputRef = ref<{ focus: () => void } | null>(null)

// Sort state
const fileSortKey = ref<'name' | 'size' | 'time'>('name')
const fileSortOrder = ref<'asc' | 'desc'>('asc')

// Upload state
const uploadInputRef = ref<HTMLInputElement | null>(null)
const isDragOver = ref(false)
const isUploading = ref(false)

// Rename modal state
const showRenameModal = ref(false)
const renameTarget = ref<sessionsApi.FSEntry | null>(null)
const renameNewName = ref('')

// Delete modal state
const showDeleteModal = ref(false)
const deleteTarget = ref<sessionsApi.FSEntry | null>(null)

// 文件预览：状态在全局 previewStore 里（ChatView 渲染并排面板），本组件只负责
// 把点击的文件塞进去。不在这里挂 FilePreviewDialog 的原因见 stores/preview.ts。
const previewStore = usePreviewStore()

const dirParent = computed(() => {
  if (!dirCurrentPath.value) return ''
  const raw = dirCurrentPath.value
  // Support both Windows backslash and Unix slash paths
  const isWinDrive = /^[A-Za-z]:/.test(raw)
  const startsWithRoot = raw.startsWith('/') || /^[A-Za-z]:[\\/]/.test(raw)
  const parts = raw.split(/[\\/]/).filter(p => p !== '' && p !== '.')
  if (parts.length === 0) return ''
  // Root reached: '/', 'D:\' -> no further parent (home)
  if (parts.length === 1) return isWinDrive ? '' : (startsWithRoot ? '/' : '')
  parts.pop()
  let parent = parts.join('/')
  if (isWinDrive && /^[A-Za-z]:$/.test(parent)) parent += '/'
  else if (startsWithRoot && !parent.startsWith('/')) parent = '/' + parent
  return parent
})

// 统一路径分隔符并忽略 Windows 大小写差异，用于"当前目录 == 会话工作目录"判断
function normalizeDirPath(p: string): string {
  let s = (p || '').trim().replace(/[\\/]+/g, '\\').replace(/[\\]+$/, '')
  if (/^[A-Za-z]:/.test(s)) s = s.toLowerCase()
  return s
}

// 是否显示"返回上一级(..)"入口。
// 带 session 时后端 resolveFSPath 会把路径严格限制在会话工作目录内，
// 在会话根目录点击".."会请求父目录并返回 "path outside session directory"。
// 因此仅在确认当前目录不是会话根目录时才显示该入口；
// 路径未知（如加载失败被清空）时也隐藏，避免反复触发错误请求。
// 没有工作目录（未选中对话或会话无 work_dir）时同样隐藏：
// 此时无目录边界可言，放行".."会让用户逐级返回到任意文件目录，
// 违背"文件浏览应限制在工作目录内"的约束。
const showParentDir = computed(() => {
  if (!dirCurrentPath.value) return false
  const root = normalizeDirPath(chatStore.currentWorkDir || '')
  if (!root) return false
  return normalizeDirPath(dirCurrentPath.value) !== root
})

const sortedFsEntries = computed(() => {
  const entries = [...fsEntries.value]
  const key = fileSortKey.value
  const order = fileSortOrder.value
  
  entries.sort((a, b) => {
    // Directories first
    if (a.is_dir !== b.is_dir) {
      return a.is_dir ? -1 : 1
    }
    
    let cmp = 0
    if (key === 'name') {
      cmp = a.name.localeCompare(b.name)
    } else if (key === 'size') {
      cmp = (a.size || 0) - (b.size || 0)
    } else if (key === 'time') {
      cmp = (a.modified || 0) - (b.modified || 0)
    }
    
    return order === 'asc' ? cmp : -cmp
  })
  
  return entries
})

const currentGoal = computed(() => goalsStore.currentGoal)
const activeGoals = computed(() => goalsStore.activeGoals)
const sessionId = computed(() => chatStore.activeSessionId || '')

let unsubTodoChange: (() => void) | null = null

onMounted(() => {
  goalsStore.loadCurrentGoal()
  goalsStore.loadGoals('active')
  configStore.loadConfig()
  loadFiles(chatStore.currentWorkDir || undefined)
  try { loadTodos() } catch (e) {}
  todosStore.ensureLiveSubscription()
  unsubTodoChange = chatStore.onTodoChange(() => {
    try { loadTodos() } catch (e) {}
  })
})

onUnmounted(() => {
  todosStore.releaseLiveSubscription()
  if (unsubTodoChange) { unsubTodoChange(); unsubTodoChange = null }
})

watch(activeTab, (newTab) => {
  if (newTab === 'files') {
    loadFiles(chatStore.currentWorkDir || undefined)
  }
})

watch(() => chatStore.currentWorkDir, (newDir) => {
  if (activeTab.value === 'files') {
    loadFiles(newDir || undefined)
  }
})

watch(() => chatStore.activeSessionId, () => {
  try { loadTodos() } catch (e) {}
})

// Goals functions
async function selectGoal(goal: Goal) {
  goalsStore.setCurrentGoal(goal)

}

function toggleExpand(goalId: string) {
  const idx = expandedGoals.value.indexOf(goalId)
  if (idx >= 0) {
    expandedGoals.value.splice(idx, 1)
  } else {
    expandedGoals.value.push(goalId)
    loadSessionGoals(goalId)
  }
}

async function loadSessionGoals(goalId: string) {
  await nextTick()
  if (goalSessions.value[goalId] !== undefined || sessionLoading.value[goalId]) return
  sessionLoading.value[goalId] = true
  try {
    const result = await getGoalSessions(goalId)
    goalSessions.value[goalId] = result.sessions || []
  } catch (e) {
    goalSessions.value[goalId] = []
  } finally {
    sessionLoading.value[goalId] = false
  }
}

// refreshGoals 手动刷新目标面板。
//
// 除了重拉 active 列表与当前目标，还要丢掉已展开目标的会话缓存再重拉：
// 会话与目标的关联可能在别的页面（目标页、会话列表）被改动，
// 只刷新列表会留下过期的「关联会话」数量和列表。
async function refreshGoals() {
  if (refreshingGoals.value) return
  refreshingGoals.value = true
  try {
    await Promise.all([
      goalsStore.loadGoals('active'),
      goalsStore.loadCurrentGoal(),
    ])
    const expanded = [...expandedGoals.value]
    goalSessions.value = {}
    await Promise.all(expanded.map(id => loadSessionGoals(id)))
  } catch (e) {
    // 刷新是低干扰操作:成功与失败都不弹提示,只在控制台留痕便于排查。
    console.error('Failed to refresh goals:', e)
  } finally {
    refreshingGoals.value = false
  }
}

async function quickUpdate(goal: Goal, progress: number) {
  try {
    await goalsStore.updateGoal(goal.id, { progress })
    message.success(t('goals.progressUpdated', { progress }))
  } catch (e) {
    message.error(t('common.operationFailed'))
  }
}

async function completeGoal(goal: Goal) {
  try {
    await goalsStore.completeGoal(goal.id)
    message.success(t('goals.goalCompleted'))
  } catch (e) {
    message.error(t('common.operationFailed'))
  }
}

function goToSession(sessionId: string) {
  router.push(`/chat?session=${sessionId}`)
}

function goToGoalsPage() {
  router.push('/goals')
}

function openNewGoal() {
  newGoalForm.title = ''
  newGoalForm.description = ''
  showNewGoalModal.value = true
}

async function createGoal() {
  if (!newGoalForm.title.trim()) {
    message.warning(t('goals.goalTitle'))
    return
  }
  
  creating.value = true
  try {
    const goal = await goalsStore.createGoal(newGoalForm.title, newGoalForm.description)
    goalsStore.setCurrentGoal(goal)
    if (sessionId.value) {
      await goalsStore.linkSession(goal.id, sessionId.value)
    }
    showNewGoalModal.value = false
    message.success(t('goals.created'))
  } catch (e: any) {
    message.error(e?.message || t('common.error'))
  } finally {
    creating.value = false
  }
}

async function unlinkSession(goal: Goal) {
  if (!sessionId.value) return
  const wasExpanded = expandedGoals.value.includes(goal.id)
  try {
    await goalsStore.unlinkSession(goal.id, sessionId.value)
    if (wasExpanded) {
      const newSessions = { ...goalSessions.value }
      delete newSessions[goal.id]
      goalSessions.value = newSessions
      await goalsStore.loadGoals('active')
      await loadSessionGoals(goal.id)
    } else {
      await goalsStore.loadGoals('active')
    }
    message.success(t('goals.unlinked'))
  } catch (e: any) {
    message.error(e?.message || t('common.operationFailed'))
  }
}

async function linkCurrentSession(goal: Goal) {
  if (!sessionId.value) return
  const wasExpanded = expandedGoals.value.includes(goal.id)
  try {
    await goalsStore.linkSession(goal.id, sessionId.value)
    if (wasExpanded) {
      const newSessions = { ...goalSessions.value }
      delete newSessions[goal.id]
      goalSessions.value = newSessions
      await goalsStore.loadGoals('active')
      await loadSessionGoals(goal.id)
    } else {
      await goalsStore.loadGoals('active')
    }
    message.success(t('goals.sessionLinked'))
  } catch (e) {
    message.error(t('common.operationFailed'))
  }
}

function formatTime(timestamp: number): string {
  const date = new Date(timestamp * 1000)
  const now = new Date()
  const diffMs = now.getTime() - date.getTime()
  const diffDays = Math.floor(diffMs / (1000 * 60 * 60 * 24))
  
  if (diffDays === 0) {
    return date.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
  } else if (diffDays === 1) {
    return t('common.yesterday')
  } else if (diffDays < 7) {
    return t('common.daysAgo', { count: diffDays })
  } else {
    return date.toLocaleDateString([], { month: 'short', day: 'numeric' })
  }
}

// File manager functions
async function loadFiles(path?: string) {
  // 只在首屏（还没有列表数据）时才占位 spinner；其余刷新一律后台原地换数据。
  // spinner 走 v-if 会把整棵列表连同打开中的下拉菜单一起卸载——用户正点向
  // 「引用到对话」时菜单被拆掉，点击被吞，表现就是"点了没反应"。
  if (!fsEntries.value.length) filesLoading.value = true
  try {
    const res = await sessionsApi.listFSEntries(path, chatStore.activeSessionId || undefined, showHiddenFiles.value)
    dirCurrentPath.value = res.current
    // 无 session 时后端会自动附加一条 ".." 父目录条目，前端已单独渲染 ".." 项，这里过滤避免重复
    fsEntries.value = (res.entries || []).filter(e => e.name !== '..')
  } catch (e) {
    // 失败时保留原列表与当前路径，避免界面闪现"空目录"；
    // 清空 dirCurrentPath 会让 showParentDir 保守隐藏 ".." 入口，
    // 防止继续点击 ".." 反复触发同样的错误。
    dirCurrentPath.value = ''
    fsEntries.value = []
    console.error('Failed to list files:', e)
    const detail = e instanceof Error ? e.message : String(e)
    message.error(`${t('chat.loadFilesFailed')}: ${detail}`)
  } finally {
    filesLoading.value = false
  }
}

function toggleHiddenFiles() {
  showHiddenFiles.value = !showHiddenFiles.value
  void loadFiles(dirCurrentPath.value || undefined)
}

function toggleSort(key: 'name' | 'size' | 'time') {
  if (fileSortKey.value === key) {
    fileSortOrder.value = fileSortOrder.value === 'asc' ? 'desc' : 'asc'
  } else {
    fileSortKey.value = key
    fileSortOrder.value = 'asc'
  }
}

const moreActions = computed(() => [
  { label: t('chat.newFolder'), key: 'newFolder', icon: () => h(NIcon, { size: 14 }, { default: () => h(AddOutline) }) },
  { label: t('chat.newFile'), key: 'newFile', icon: () => h(NIcon, { size: 14 }, { default: () => h(FileTrayOutline) }) },
  { label: t('chat.uploadFile'), key: 'upload', icon: () => h(NIcon, { size: 14 }, { default: () => h(CloudUploadOutline) }), disabled: !dirCurrentPath.value },
  { label: t('chat.downloadZip'), key: 'downloadZip', icon: () => h(NIcon, { size: 14 }, { default: () => h(DownloadOutline) }), disabled: !dirCurrentPath.value || isDownloading.value },
  { type: 'divider', key: 'd1' },
  { label: t('chat.showHidden'), key: 'showHidden', icon: () => h(NIcon, { size: 14 }, { default: () => h(EyeOutline) }) },
])

function handleMoreAction(key: string) {
  switch (key) {
    case 'newFolder': startNewFolder(); break
    case 'newFile': startNewFile(); break
    case 'upload': triggerUpload(); break
    case 'downloadZip': downloadZip(); break
    case 'showHidden': toggleHiddenFiles(); break
  }
}

function navigateDir(path: string) {
  if (!path && path !== '') return
  cancelNewItem()
  loadFiles(path || undefined)
}

async function handleFileClick(entry: sessionsApi.FSEntry) {
  if (entry.is_dir) {
    navigateDir(entry.path)
  } else {
    // Show file preview
    openFilePreview(entry)
  }
}

// 打开预览：只负责把目标文件交给全局预览状态；类型判定、内容加载、
// 高亮、全屏、刷新都在 FilePreviewPanel 内部完成（面板是只读的）。
function openFilePreview(entry: sessionsApi.FSEntry) {
  previewStore.open({
    name: entry.name,
    size: entry.size,
    fsPath: entry.path,
    sessionId: chatStore.activeSessionId || undefined,
  })
}

function startNewFolder() {
  showNewFolderInput.value = true
  showNewFileInput.value = false
  newItemName.value = ''
  nextTick(() => {
    newItemInputRef.value?.focus()
  })
}

function startNewFile() {
  showNewFileInput.value = true
  showNewFolderInput.value = false
  newItemName.value = ''
  nextTick(() => {
    newItemInputRef.value?.focus()
  })
}

function cancelNewItem() {
  setTimeout(() => {
    showNewFolderInput.value = false
    showNewFileInput.value = false
    newItemName.value = ''
  }, 150)
}

async function createNewItem() {
  const name = newItemName.value.trim()
  if (!name) {
    cancelNewItem()
    return
  }
  
  try {
    if (showNewFolderInput.value) {
      await sessionsApi.createDir(dirCurrentPath.value, name, chatStore.activeSessionId || undefined)
    } else {
      // Create empty file
      const filePath = dirCurrentPath.value ? `${dirCurrentPath.value}/${name}` : name
      await sessionsApi.writeFSFile(filePath, '', chatStore.activeSessionId || undefined)
    }
    newItemName.value = ''
    showNewFolderInput.value = false
    showNewFileInput.value = false
    loadFiles(dirCurrentPath.value)
    message.success(showNewFolderInput.value ? t('chat.folderCreated') : t('chat.fileCreated'))
  } catch (e: any) {
    message.error(e?.message || t('common.operationFailed'))
  }
}

function downloadFile(url: string, filename?: string) {
  const link = document.createElement('a')
  link.href = url
  link.download = filename || 'download'
  link.style.display = 'none'
  document.body.appendChild(link)
  link.click()
  document.body.removeChild(link)
  message.success(t('common.downloadStarted'))
}

async function downloadZip() {
  if (!dirCurrentPath.value) return
  try {
    // 票据是异步换来的：<a href> 带不上 Authorization 头，所以只能先把
    // 「这一次打包」的权限（含 hidden 语义）签进 URL，再交给浏览器下载。
    const url = await sessionsApi.getFSZipUrl(dirCurrentPath.value, chatStore.activeSessionId!, showHiddenFiles.value)
    downloadFile(url, 'files.zip')
  } catch (err: unknown) {
    message.error(err instanceof Error ? err.message : t('common.operationFailed'))
  }
}

// ---- 右键上下文菜单 ----
// 与行尾「…」下拉共用同一组动作（getFileActions），只是触发方式不同：
// 右键不受滚轮滚动后的 hover 漂移影响，也不需要瞄准小按钮。
const ctxMenuShow = ref(false)
const ctxMenuX = ref(0)
const ctxMenuY = ref(0)
const ctxEntry = ref<sessionsApi.FSEntry | null>(null)
const ctxOptions = computed(() => (ctxEntry.value ? getFileActions(ctxEntry.value) : []))

function openFileContextMenu(e: MouseEvent, entry: sessionsApi.FSEntry) {
  ctxEntry.value = entry
  ctxMenuX.value = e.clientX
  ctxMenuY.value = e.clientY
  ctxMenuShow.value = true
}

function onCtxSelect(key: string) {
  ctxMenuShow.value = false
  if (ctxEntry.value) void handleFileAction(key, ctxEntry.value)
}

function getFileActions(entry: sessionsApi.FSEntry): any[] {
  const actions: any[] = []

  // 引用到对话：把该条目作为引用 chip 插入输入框，让 AI 明确知道要处理哪个文件
  actions.push({
    label: t('chat.referenceToChat'),
    key: 'reference',
    icon: () => h(NIcon, { size: 14 }, { default: () => h(ChatbubblesOutline) }),
  })

  if (!entry.is_dir) {
    actions.push({
      label: t('chat.download'),
      key: 'download',
      icon: () => h(NIcon, { size: 14 }, { default: () => h(DownloadOutline) }),
    })
  }
  
  actions.push({
    label: t('chat.rename'),
    key: 'rename',
    icon: () => h(NIcon, { size: 14 }, { default: () => h(PencilOutline) }),
  })
  
  actions.push({
    label: t('chat.delete'),
    key: 'delete',
    icon: () => h(NIcon, { size: 14 }, { default: () => h(TrashOutline) }),
    props: { style: { color: '#d03050' } },
  })
  
  return actions
}

async function handleFileAction(key: string, entry: sessionsApi.FSEntry) {
  if (key === 'reference') {
    // 引用到对话：写入共享 store，ChatView 输入框消费后转成引用 chip。
    // 只传路径不传内容——文件本来就在工作区里，模型用文件工具即可读取。
    if (!chatStore.activeSessionId) return
    const added = chatStore.addFileRef({
      sessionId: chatStore.activeSessionId,
      name: entry.name,
      path: entry.path,
    })
    // 重复引用也要有反馈：胶囊不会新增（同 path 同 id），静默会被当成"没反应"
    if (added) message.success(t('chat.referencedToChat'))
    else message.info(t('chat.alreadyReferenced'))
  } else if (key === 'download') {
    try {
      const url = await sessionsApi.getFSDownloadUrl(entry.path, chatStore.activeSessionId || undefined)
      downloadFile(url, entry.name)
    } catch (err: unknown) {
      message.error(err instanceof Error ? err.message : t('common.operationFailed'))
    }
  } else if (key === 'rename') {
    renameTarget.value = entry
    renameNewName.value = entry.name
    showRenameModal.value = true
  } else if (key === 'delete') {
    deleteTarget.value = entry
    showDeleteModal.value = true
  }
}

async function confirmRename() {
  if (!renameTarget.value || !renameNewName.value.trim()) {
    showRenameModal.value = false
    return
  }
  const newName = renameNewName.value.trim()
  if (newName === renameTarget.value.name) {
    showRenameModal.value = false
    return
  }
  try {
    await sessionsApi.renameFSPath(renameTarget.value.path, newName, chatStore.activeSessionId || undefined)
    loadFiles(dirCurrentPath.value)
    message.success(t('chat.renamed'))
  } catch (e: any) {
    message.error(e?.message || t('common.operationFailed'))
  } finally {
    showRenameModal.value = false
    renameTarget.value = null
  }
}

async function confirmDelete() {
  if (!deleteTarget.value) {
    showDeleteModal.value = false
    return
  }
  try {
    await sessionsApi.deleteFSPath(deleteTarget.value.path, chatStore.activeSessionId || undefined)
    loadFiles(dirCurrentPath.value)
    message.success(t('chat.deleted'))
  } catch (e: any) {
    message.error(e?.message || t('common.operationFailed'))
  } finally {
    showDeleteModal.value = false
    deleteTarget.value = null
  }
}

function formatSize(bytes: number): string {
  if (bytes === 0) return '0 B'
  const k = 1024
  const sizes = ['B', 'KB', 'MB', 'GB']
  const i = Math.floor(Math.log(bytes) / Math.log(k))
  return parseFloat((bytes / Math.pow(k, i)).toFixed(1)) + ' ' + sizes[i]
}

function triggerUpload() {
  uploadInputRef.value?.click()
}

async function handleUploadChange(e: Event) {
  const input = e.target as HTMLInputElement
  if (!input.files || !input.files.length || !dirCurrentPath.value) return
  await doUpload(Array.from(input.files))
  input.value = ''
}

function onDragOver(e: DragEvent) {
  if (!dirCurrentPath.value) return
  if (e.dataTransfer?.types.includes('Files')) {
    isDragOver.value = true
  }
}

function onDragLeave() {
  isDragOver.value = false
}

async function onDrop(e: DragEvent) {
  isDragOver.value = false
  if (!dirCurrentPath.value || !e.dataTransfer?.files.length) return
  await doUpload(Array.from(e.dataTransfer.files))
}

async function doUpload(files: File[]) {
  if (!files.length || !dirCurrentPath.value) return
  isUploading.value = true
  try {
    const result = await sessionsApi.uploadFSToDir(dirCurrentPath.value, files, chatStore.activeSessionId || undefined)
    message.success(t('chat.uploadSuccess', { count: result.count }))
    loadFiles(dirCurrentPath.value)
  } catch (e: any) {
    message.error(e?.message || t('chat.uploadFail'))
  } finally {
    isUploading.value = false
  }
}
</script>

<style scoped>
.right-sidebar {
  width: 280px;
  border-left: 1px solid #e0e0e0;
  background: #fff;
  display: flex;
  flex-direction: column;
  position: relative;
  transition: width 0.2s;
  flex-shrink: 0;
}

.right-sidebar.collapsed {
  width: 48px;
}

/* Resize handle: 6px hot zone on the sidebar's left edge */
.resize-handle {
  position: absolute;
  left: -3px;
  top: 0;
  bottom: 0;
  width: 6px;
  cursor: col-resize;
  z-index: 11;
}
.resize-handle:hover {
  background: rgba(24, 160, 88, 0.25);
}

/* ---- Terminal tab（固定明亮主题）---- */
.terminal-tab { min-height: 0; }
.terminal-header-left {
  display: flex;
  align-items: center;
  gap: 6px;
  flex: 1;
  min-width: 0;
  overflow: hidden;
}
/* 窄侧栏下标题不换行、按钮组不折行，空间让给 cwd 徽标 */
.terminal-header { flex-wrap: nowrap; }
.terminal-header .tab-header-left,
.terminal-header-left .n-text {
  white-space: nowrap;
  flex-shrink: 0;
}
.terminal-header .n-space {
  flex-wrap: nowrap !important;
  flex-shrink: 0;
}
.terminal-cwd-chip {
  font-family: Consolas, 'Courier New', monospace;
  font-size: 11px;
  /* 自然宽度、空间不足时截断；给一个上限防止把按钮组挤出容器 */
  flex: 0 1 auto;
  max-width: 140px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  padding: 1px 8px;
  border-radius: 10px;
  background: rgba(24, 160, 88, 0.12);
  color: #18a058;
}

.terminal-output {
  flex: 1;
  overflow-y: auto;
  padding: 10px 12px;
  font-family: Consolas, 'Courier New', monospace;
  font-size: 12px;
  line-height: 1.55;
  min-height: 120px;
  /* 明亮主题：暖白纸感底 + 墨色文字 */
  background: #f7f8f5;
  color: #2c3440;
}

.terminal-empty {
  height: 100%;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
}
.terminal-line { white-space: pre-wrap; word-break: break-all; }
/* 命令行：提示符绿色三角 + 命令文本加粗着色 */
.terminal-line.cmd { margin-top: 6px; }
.terminal-line.cmd:first-child { margin-top: 0; }
.terminal-line.cmd .terminal-text {
  color: #1f6feb;
  font-weight: 600;
}
.terminal-prompt-arrow {
  color: #18a058;
  font-weight: 700;
  margin-right: 6px;
}
/* 错误行红色 */
.terminal-line.err .terminal-text { color: #d03050; }
/* 状态徽标行：小号浅色，✓ 绿 / ✗ 红 */
.terminal-line.status { margin: 2px 0 0 0; }
.terminal-line.status .terminal-status {
  font-size: 11px;
  opacity: 0.85;
}
.terminal-line.status .status-bad { color: #d03050; }
.terminal-line.running { padding: 4px 0; }
.terminal-spinner {
  display: inline-block;
  width: 1.2em;
  color: #18a058;
  font-family: inherit;
}
.terminal-spinner-label { color: #999; }

.terminal-input-row {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 6px 12px;
  flex-shrink: 0;
  border-top: 1px solid #e0e2e6;
  background: #ffffff;
}
.terminal-prompt-static { margin-right: 0; }
.terminal-input {
  flex: 1;
  min-width: 0;
  background: transparent;
  border: none;
  outline: none;
  font-family: Consolas, 'Courier New', monospace;
  font-size: 12px;
  color: #2c3440;
}
.terminal-input:focus-visible {
  outline: 2px solid #2080f0;
  outline-offset: 2px;
  border-radius: 4px;
}
.terminal-input::placeholder { color: #b0b5bd; }

.collapse-toggle {
  position: absolute;
  left: -14px;
  top: 50%;
  transform: translateY(-50%);
  /* 必须高于左侧 resize-handle（z-index 11），否则拖拽热区盖住按钮右半边，
     按钮在缝隙里点不到。 */
  z-index: 12;
  background: #fff !important;
  border: 1px solid #e0e0e0 !important;
  box-shadow: 0 2px 8px rgba(0,0,0,0.1);
}

.sidebar-content {
  flex: 1;
  display: flex;
  flex-direction: column;
  overflow: hidden;
}

/* ---- Todo Panel (Top of right sidebar) ---- */
.todo-panel {
  flex-shrink: 0;
  border-bottom: 1px solid #e8e8e8;
  background: #fcfdff;
}
.todo-panel.collapsed .todo-panel-body { display: none; }

.todo-panel-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 8px 10px 8px 14px;
  cursor: pointer;
  border-bottom: 1px solid transparent;
  user-select: none;
}
.todo-panel-header:hover { background: #f5f8ff; }

.todo-panel-title {
  display: flex;
  align-items: center;
  gap: 5px;
  font-size: 12px;
  font-weight: 700;
  color: #333;
}
.todo-panel-count {
  background: #2d8cf0;
  color: #fff;
  font-size: 10px;
  font-weight: 700;
  padding: 0 6px;
  border-radius: 10px;
  line-height: 16px;
  min-width: 16px;
  text-align: center;
}
.todo-panel-actions {
  display: flex;
  align-items: center;
  gap: 2px;
}
.todo-panel-right {
  display: flex;
  align-items: center;
  gap: 4px;
}
.todo-panel-collapse-icon { margin-left: 2px; }

.todo-panel-body {
  padding: 6px 10px 10px 14px;
}

.todo-new-box {
  margin-bottom: 8px;
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.todo-new-tools {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 4px;
  flex-wrap: wrap;
}
.todo-new-btns { display: flex; gap: 4px; }

.todo-list-wrap {
  max-height: calc((100vh - 120px) * 0.333);
  min-height: 140px;
  overflow-y: auto;
}

.todo-list { display: flex; flex-direction: column; gap: 2px; }
.todo-list.completed { opacity: 0.85; margin-top: 4px; }

.todo-item {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 5px 6px;
  border-radius: 6px;
  transition: background 0.15s;
  background: #fff;
  border: 1px solid #f0f0f0;
}
.todo-item:hover { background: #f5f8ff; border-color: #d8e4ff; }
.todo-item .todo-delete {
  flex-shrink: 0;
  opacity: 0;
  transition: opacity 0.15s;
}
.todo-item:hover .todo-delete {
  opacity: 1;
}
.todo-item.done { background: #f7fff7; }
.todo-item.done .todo-title {
  text-decoration: line-through;
  color: #888;
}
.todo-item.priority-high { border-left: 3px solid #e44234; }
.todo-item.priority-medium { border-left: 3px solid #f0a020; }
.todo-item.priority-low { border-left: 3px solid #6a9955; }

.todo-check {
  flex-shrink: 0;
  cursor: default;
  width: 18px;
  height: 18px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  border-radius: 4px;
}
.todo-check:hover { background: transparent; }
.todo-check.checked:hover { background: transparent; }

.todo-info {
  flex: 1;
  min-width: 0;
  display: flex;
  align-items: center;
  gap: 6px;
}
.todo-title {
  font-size: 12px;
  color: #333;
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.todo-priority-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex-shrink: 0;
}
.todo-del-btn { opacity: 0.4; flex-shrink: 0; }
.todo-item:hover .todo-del-btn { opacity: 1; }

.todo-completed-toggle {
  margin-top: 6px;
  padding-top: 4px;
  border-top: 1px dashed #eee;
}

.todo-empty {
  padding: 14px 8px;
  text-align: center;
  font-size: 11px;
  color: #999;
}

/* Tab navigation */
.sidebar-tabs {
  display: flex;
  border-bottom: 1px solid #e0e0e0;
  flex-shrink: 0;
}

.tab-item {
  flex: 1;
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  padding: 10px 8px;
  cursor: pointer;
  font-size: 13px;
  color: #666;
  transition: all 0.2s;
  border-bottom: 2px solid transparent;
}

.tab-item:hover {
  color: #333;
  background: #f5f5f5;
}

.tab-item.active {
  color: #18a058;
  border-bottom-color: #18a058;
}

.tab-content {
  flex: 1;
  display: flex;
  flex-direction: column;
  overflow: hidden;
}

.tab-header {
  padding: 10px 12px;
  border-bottom: 1px solid #f0f0f0;
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-shrink: 0;
}

/* Goals section */
.goal-list {
  flex: 1;
  overflow-y: auto;
  padding: 8px;
}

.goal-card {
  background: #fafafa;
  border-radius: 8px;
  margin-bottom: 8px;
  padding: 8px;
  cursor: pointer;
  transition: background 0.2s;
  position: relative;
  word-break: break-all;
  overflow-wrap: break-word;
}

.goal-card:hover {
  background: #f0f0f0;
}

.goal-card.active {
  background: #e8f4ff;
  border: 1px solid #2080f0;
}

.goal-card-header {
  padding: 4px;
}

.goal-card-details {
  padding: 8px 4px;
  border-top: 1px solid #e0e0e0;
  margin-top: 4px;
}

.goal-progress {
  margin-bottom: 8px;
}

.linked-sessions {
  margin-top: 8px;
  padding-top: 8px;
  border-top: 1px solid #e0e0e0;
}

.session-items {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.session-item {
  padding: 4px 6px;
  background: #fff;
  border-radius: 4px;
  cursor: pointer;
  transition: background 0.2s;
}

.session-item:hover {
  background: #e8f4ff;
}

.expand-toggle {
  position: absolute;
  right: 4px;
  top: 8px;
}

/* Files section */
.files-breadcrumb {
  display: flex;
  align-items: center;
  gap: 2px;
  padding: 6px 12px;
  border-bottom: 1px solid #f0f0f0;
  flex-shrink: 0;
  overflow-x: auto;
  flex-wrap: nowrap;
}

.breadcrumb-item {
  flex-shrink: 0;
  font-size: 12px !important;
}

.breadcrumb-sep {
  flex-shrink: 0;
  margin: 0 1px;
}

.breadcrumb-path {
  font-size: 12px;
  font-family: monospace;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  flex: 1;
  min-width: 0;
}

.files-sort-header {
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 4px 12px;
  border-bottom: 1px solid #f0f0f0;
  background: #fafafa;
  flex-shrink: 0;
}

.files-sort-header .n-button {
  font-size: 12px;
  height: 24px;
  padding: 0 8px;
}

.files-sort-header .sort-active {
  color: #2080f0;
  font-weight: 500;
}

.files-new-input {
  padding: 8px 12px;
  border-bottom: 1px solid #f0f0f0;
  flex-shrink: 0;
}

.files-tree {
  flex: 1;
  overflow-y: auto;
  padding: 4px 8px;
  position: relative;
}

.files-tree.drag-over {
  background: rgba(24, 160, 88, 0.06);
  outline: 2px dashed #18a058;
  outline-offset: -4px;
  border-radius: 4px;
}

.drag-overlay {
  position: absolute;
  inset: 0;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 8px;
  background: rgba(255, 255, 255, 0.85);
  border-radius: 4px;
  z-index: 5;
  pointer-events: none;
}

.file-tree-item {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 6px 8px;
  border-radius: 4px;
  cursor: pointer;
  font-size: 12px;
  transition: background 0.15s;
}

.file-tree-item:hover {
  background: #f0f0f0;
}

/* Dot-prefixed (hidden) entries shown via the eye toggle: dimmed to keep
   the visual hierarchy clear. */
  .file-tree-item.is-hidden .file-name {
    opacity: 0.55;
    font-style: italic;
  }
  
  /* ".." go-to-parent virtual entry */
  .file-tree-item.parent-dir-item .file-name {
    font-weight: 600;
    opacity: 0.8;
  }

.file-tree-item:hover .file-actions {
  opacity: 1;
}

.file-name {
  flex: 1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.file-size {
  font-size: 10px;
  color: #999;
  margin-right: 4px;
}

.file-actions {
  opacity: 0;
  transition: opacity 0.15s;
}

.files-empty,
.files-loading {
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px;
}

.collapsed-indicator {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  height: 100%;
  padding: 8px;
}

/* Mobile backdrop */
.right-sidebar-backdrop {
  position: fixed;
  inset: 0;
  background: transparent;
  z-index: 199;
}

/* 窄窗口（<=900px）：右栏改为浮层抽屉。
   断点与 ChatView 的窄窗口断点、右侧拉手 .right-sidebar-fab 的显隐断点一致。
   浮层不占布局宽度，因此对话区在 800px 窗口下仍有完整可用宽度。 */
@media (max-width: 900px) {
  .right-sidebar {
    position: fixed;
    right: 0;
    top: 0;
    bottom: 0;
    z-index: 200;
    width: 280px;
    transform: translateX(100%);
    transition: transform 0.3s ease;
    box-shadow: -2px 0 12px rgba(0, 0, 0, 0.15);
  }

  .right-sidebar.mobile-visible {
    transform: translateX(0);
  }

  .right-sidebar.mobile-hidden {
    transform: translateX(100%);
  }

  .right-sidebar.collapsed {
    width: 280px;
  }

  .collapse-toggle {
    display: none;
  }

  .right-sidebar.collapsed .sidebar-content {
    display: flex !important;
  }

  .right-sidebar.collapsed .collapsed-indicator {
    display: none;
  }
}

/* Dark mode */
@media (prefers-color-scheme: dark) {
  .preview-toolbar {
    background: #252525;
    border-color: #333;
  }
  
  .preview-content-container {
    border-color: #333;
    background: #1e1e1e;
  }
  
  .preview-content {
    background: #1e1e1e;
    color: #ddd;
  }
  
  .preview-textarea {
    background: #1e1e1e;
    color: #ddd;
  }
  
  .preview-textarea:focus {
    box-shadow: inset 0 0 0 2px #409eff;
  }
  
  .unsaved-hint {
    background: #3a3520;
    border-color: #615635;
  }

  .right-sidebar {
    background: #1e1e1e;
    border-left-color: #333;
  }
  
  .collapse-toggle {
    background: #1e1e1e !important;
    border-color: #333 !important;
  }

  .resize-handle:hover {
    background: rgba(24, 160, 88, 0.35);
  }

  .right-sidebar-backdrop {
    background: rgba(0, 0, 0, 0.6);
  }

  /* Todo Panel Dark Mode */
  .todo-panel { background: #1a1a1c; border-bottom-color: #2a2a2c; }
  .todo-panel-header:hover { background: #222429; }
  .todo-panel-title { color: #ddd; }
  .todo-panel-count { background: #3a6cd2; }
  .todo-empty { color: #666; }
  .todo-item {
    background: #232325;
    border-color: #2e2e30;
  }
  .todo-item:hover { background: #2a2d33; border-color: #3a4a70; }
  .todo-item.done { background: #1d2a1d; }
  .todo-title { color: #ddd; }
  .todo-check:hover { background: transparent; }
  .todo-check.checked:hover { background: transparent; }
  .todo-completed-toggle { border-top-color: #333; }
  
  .sidebar-tabs {
    border-bottom-color: #333;
  }
  
  .tab-item {
    color: #999;
  }
  
  .tab-item:hover {
    color: #fff;
    background: #2a2a2a;
  }
  
  .tab-item.active {
    color: #18a058;
  }
  
  .tab-header {
    border-bottom-color: #333;
  }
  
  .goal-card {
    background: #252525;
  }
  
  .goal-card:hover {
    background: #2d2d2d;
  }
  
  .goal-card.active {
    background: #1a3a5c;
    border-color: #2080f0;
  }
  
  .session-item {
    background: #1e1e1e;
  }
  
  .session-item:hover {
    background: #2a4a6c;
  }
  
  .goal-card-details {
    border-top-color: #333;
  }
  
  .linked-sessions {
    border-top-color: #333;
  }
  
  .files-breadcrumb {
    border-bottom-color: #333;
  }
  
  .files-new-input {
    border-bottom-color: #333;
  }
  
  .file-tree-item:hover {
    background: #2a2a2a;
  }
  
  .file-tree-item.parent-dir-item .file-name {
    opacity: 0.8;
  }
}
</style>