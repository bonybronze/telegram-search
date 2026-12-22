<script setup lang="ts">
import {
  computed,
  onBeforeUnmount,
  onMounted,
  reactive,
  ref,
  watch,
} from "vue";
import { ElMessage, ElMessageBox } from "element-plus";
import { api, dateTime } from "../lib/api";
import { Connection, Refresh, Key, Clock } from "../lib/icons";

type DeliveryState = {
  mode: string;
  status?: string;
  url?: string;
  suggested_url?: string;
  max_connections?: number;
  updated_at?: string;
  secret_configured?: boolean;
  last_error?: string;
  remote?: {
    url?: string;
    pending_update_count?: number;
    last_error_date?: number;
    last_error_message?: string;
    max_connections?: number;
    ip_address?: string;
  };
  queue?: {
    available?: boolean;
    pending?: number;
    pending_capped?: boolean;
    processing?: number;
    processing_capped?: boolean;
    dead?: number;
    dead_capped?: boolean;
    oldest_pending_seconds?: number;
  };
  worker?: {
    running?: boolean;
    mode?: string;
    receive_status?: string;
    receive_verified?: boolean;
    receive_error?: string;
    last_poll_success_at?: string;
    last_webhook_received_at?: string;
    webhook_verified?: boolean;
  };
};

const props = defineProps<{
  editable: boolean;
  configured?: boolean;
  credentialKey?: string;
}>();
const emit = defineEmits<{ saved: [] }>();
const state = ref<DeliveryState>({ mode: "long_polling" });
const loaded = ref(false);
const loading = ref(false);
const saving = ref(false);
const deleting = ref(false);
const confirming = ref(false);
const error = ref("");
const form = reactive<{ url: string; maxConnections: number | undefined }>({
  url: "",
  maxConnections: 20,
});
let disposed = false;
let requestVersion = 0;
const busy = computed(() => loading.value || saving.value || deleting.value);
const isWebhook = computed(() => state.value?.mode === "webhook");
const hasWebhook = computed(
  () =>
    isWebhook.value ||
    ["setting", "deleting", "error"].includes(state.value.mode) ||
    !!state.value.remote?.url,
);
const connectionLabel = computed(() =>
  isWebhook.value
    ? "Webhook 实时推送"
    : state.value.mode === "long_polling"
      ? "长轮询"
      : "接收方式切换中",
);
const statusLabels: Record<string, string> = {
  active: "已启用",
  ready: "已就绪",
  configured: "已配置",
  running: "运行中",
  switching: "正在切换",
  setting: "正在设置",
  deleting: "正在删除",
  pending: "等待连接",
  error: "需要检查",
  mismatch: "配置不一致",
  inactive: "未启用",
  disabled: "未启用",
};
const statusLabel = computed(
  () =>
    statusLabels[state.value?.status || ""] ||
    (isWebhook.value ? "Webhook 模式" : "长轮询模式"),
);
const receiveStatusLabels: Record<string, string> = {
  polling_healthy: "长轮询正常",
  polling_starting: "长轮询启动中",
  polling_stale: "长轮询超时",
  webhook_healthy: "Webhook 已收到回调",
  webhook_ready: "Webhook 配置已核验，等待回调",
  webhook_unverified: "Webhook 尚未核验",
  unhealthy: "Telegram 接收异常",
  receive_paused: "Telegram 接收已暂停",
  worker_offline: "工作进程未运行",
  unknown: "接收状态未知",
};
const receiveStatusType = computed(() =>
  ["polling_healthy", "webhook_healthy"].includes(
    state.value.worker?.receive_status || "",
  )
    ? "success"
    : ["webhook_ready", "polling_starting"].includes(
          state.value.worker?.receive_status || "",
        )
      ? "info"
      : "warning",
);
const receiveStatusLabel = computed(
  () =>
    receiveStatusLabels[state.value.worker?.receive_status || ""] ||
    state.value.worker?.receive_status ||
    "状态未知",
);
const stateWarning = computed(
  () =>
    !!state.value?.last_error ||
    ["error", "mismatch"].includes(state.value?.status || "") ||
    (isWebhook.value && state.value?.remote && !state.value.remote.url),
);
const latestRemoteError = computed(() => {
  const value = Number(state.value?.remote?.last_error_date || 0);
  return value
    ? new Date(value * 1000).toLocaleString("zh-CN", { hour12: false })
    : "—";
});
const oldestPending = computed(() => {
  const value = Math.max(
    0,
    Number(state.value?.queue?.oldest_pending_seconds || 0),
  );
  if (value < 60) return `${Math.floor(value)} 秒`;
  return `${Math.floor(value / 60)} 分 ${Math.floor(value % 60)} 秒`;
});
function queueCount(
  value: number | undefined,
  capped: boolean | undefined,
  available: boolean | undefined,
) {
  if (available === false || value === undefined) return "—";
  return `${value.toLocaleString()}${capped ? "+" : ""}`;
}

function applyState(value: DeliveryState, syncForm: boolean) {
  state.value = value;
  loaded.value = true;
  if (syncForm) {
    form.url = value.url || value.suggested_url || "";
    form.maxConnections = Number(value.max_connections || 20);
  }
}

async function refresh(syncForm = false) {
  if (saving.value || deleting.value) return;
  const version = ++requestVersion;
  loading.value = true;
  error.value = "";
  try {
    const value = await api<DeliveryState>("/admin/api/bot/webhook");
    if (!disposed && version === requestVersion) {
      applyState(value, syncForm || !loaded.value);
    }
  } catch (e) {
    if (!disposed && version === requestVersion)
      error.value = (e as Error).message;
  } finally {
    if (!disposed && version === requestVersion) loading.value = false;
  }
}

async function save() {
  if (busy.value || !props.editable || !props.configured) return;
  error.value = "";
  try {
    const url = new URL(form.url.trim());
    if (
      url.protocol !== "https:" ||
      url.username ||
      url.password ||
      url.hash ||
      url.search ||
      url.hostname !== window.location.hostname ||
      (url.port && url.port !== "443") ||
      url.pathname !== "/api/telegram/webhook"
    )
      throw new Error();
  } catch {
    error.value =
      "请使用当前后台同一域名的 HTTPS 地址，以 /api/telegram/webhook 结尾，使用 443 端口且不含查询参数。";
    return;
  }
  if (
    !Number.isInteger(form.maxConnections) ||
    !form.maxConnections ||
    form.maxConnections < 1 ||
    form.maxConnections > 100
  ) {
    error.value = "并发连接数须为 1–100 的整数。";
    return;
  }
  saving.value = true;
  try {
    const value = await api<DeliveryState>("/admin/api/bot/webhook", {
      url: form.url.trim(),
      max_connections: form.maxConnections,
    });
    if (disposed) return;
    applyState(value, true);
    emit("saved");
    ElMessage.success("Webhook 设置已保存");
  } catch (e) {
    if (!disposed) error.value = (e as Error).message;
  } finally {
    if (!disposed) saving.value = false;
  }
}

async function remove() {
  if (busy.value || confirming.value || !props.editable || !hasWebhook.value)
    return;
  confirming.value = true;
  try {
    await ElMessageBox.confirm(
      "删除后将切回长轮询。未处理的消息会保留，Bot Token 不会改变，无需重新启动服务。",
      "删除 Webhook？",
      {
        confirmButtonText: "删除并切回长轮询",
        cancelButtonText: "取消",
        type: "warning",
        distinguishCancelAndClose: true,
      },
    );
  } catch {
    return;
  } finally {
    confirming.value = false;
  }
  if (disposed || busy.value || !props.editable) return;
  deleting.value = true;
  error.value = "";
  try {
    const value = await api<DeliveryState>("/admin/api/bot/webhook/delete", {});
    if (disposed) return;
    applyState(value, true);
    emit("saved");
    ElMessage.success("Webhook 已删除，已切回长轮询");
  } catch (e) {
    if (!disposed) error.value = (e as Error).message;
  } finally {
    if (!disposed) deleting.value = false;
  }
}

watch(
  () => props.credentialKey,
  () => void refresh(true),
);
onMounted(() => void refresh(true));
onBeforeUnmount(() => {
  disposed = true;
  requestVersion++;
});
defineExpose({ refresh });
</script>

<template>
  <section
    class="panel bot-delivery-panel"
    aria-labelledby="bot-delivery-heading"
  >
    <div class="panel-heading delivery-heading">
      <div>
        <h2 id="bot-delivery-heading">消息接收方式</h2>
        <p>线上使用 Webhook 推送，本地保留长轮询调试</p>
      </div>
      <el-button
        :icon="Refresh"
        :loading="loading"
        :disabled="saving || deleting"
        @click="refresh(false)"
      >
        刷新状态
      </el-button>
    </div>
    <div v-if="error" class="delivery-error" role="alert">{{ error }}</div>
    <el-skeleton v-if="loading && !loaded" :rows="4" animated />
    <template v-if="loaded">
      <div class="delivery-mode">
        <span class="delivery-mode-icon"
          ><el-icon><Connection /></el-icon
        ></span>
        <div class="delivery-mode-copy">
          <strong>{{ connectionLabel }}</strong>
          <span>{{
            isWebhook
              ? "Telegram 主动推送，接收后进入处理队列"
              : state.mode === "long_polling"
                ? "服务器主动接收 Telegram 更新"
                : "请刷新查看结果，设置失败时可重试或切回长轮询"
          }}</span>
        </div>
        <el-tag
          :type="stateWarning ? 'warning' : isWebhook ? 'success' : 'info'"
          >{{ statusLabel }}</el-tag
        >
      </div>

      <div v-if="state.last_error" class="delivery-error" role="status">
        {{ state.last_error }}
      </div>

      <el-form
        v-if="editable"
        label-position="top"
        class="delivery-form"
        @submit.prevent="save"
      >
        <el-form-item label="HTTPS 回调地址" for="bot-webhook-url">
          <el-input
            id="bot-webhook-url"
            v-model="form.url"
            type="url"
            :disabled="busy"
            placeholder="https://你的域名/api/telegram/webhook"
            autocomplete="off"
            autocapitalize="off"
            :spellcheck="false"
            maxlength="500"
            aria-describedby="bot-webhook-url-help"
          />
          <p id="bot-webhook-url-help" class="field-help">
            使用本站可公开访问的 HTTPS 地址。系统自动生成验证密钥，不需要填写
            Bot Token。
          </p>
        </el-form-item>
        <el-form-item label="Webhook 并发连接数" for="bot-webhook-connections">
          <div class="delivery-connections">
            <el-input-number
              id="bot-webhook-connections"
              v-model="form.maxConnections"
              :min="1"
              :max="100"
              :step="1"
              :precision="0"
              :disabled="busy"
              aria-describedby="bot-webhook-connections-help"
            />
            <span>建议 20，范围 1–100</span>
          </div>
          <p id="bot-webhook-connections-help" class="field-help">
            这是 Telegram 向本站推送的连接数，不是搜索任务的处理线程数。
          </p>
        </el-form-item>
        <div class="delivery-actions">
          <el-button
            type="primary"
            native-type="submit"
            :loading="saving"
            :disabled="loading || deleting || !configured || !form.url.trim()"
          >
            {{ hasWebhook ? "更新 Webhook" : "设置 Webhook" }}
          </el-button>
          <el-button
            v-if="hasWebhook"
            type="danger"
            plain
            :loading="deleting"
            :disabled="loading || saving || confirming"
            @click="remove"
          >
            删除并切回长轮询
          </el-button>
        </div>
        <p v-if="!configured" class="field-help">
          请先验证并保存 Bot Token，再设置 Webhook。
        </p>
      </el-form>
      <p v-else class="field-help delivery-readonly">
        当前为只读权限；配置接收方式需要机器人 Webhook
        管理及对应字段的写入权限。
      </p>

      <div class="delivery-details">
        <dl>
          <div>
            <dt>Telegram 当前地址</dt>
            <dd class="delivery-url">
              {{
                state.remote
                  ? state.remote.url || "未设置 Webhook"
                  : "暂未获取，点击刷新状态"
              }}
            </dd>
          </div>
          <div>
            <dt>安全校验</dt>
            <dd class="delivery-security">
              <el-icon><Key /></el-icon
              >{{
                state.secret_configured
                  ? "请求验证密钥已配置"
                  : "设置 Webhook 时自动生成"
              }}
            </dd>
          </div>
          <div>
            <dt>最近配置更新</dt>
            <dd>{{ dateTime(state.updated_at) }}</dd>
          </div>
        </dl>
      </div>

      <div v-if="state.worker" class="delivery-monitor delivery-receive">
        <div class="delivery-monitor-heading">
          <strong>Telegram 更新接收</strong>
          <el-tag :type="receiveStatusType">{{
            receiveStatusLabel
          }}</el-tag>
        </div>
        <p v-if="state.worker.receive_error" class="field-help">
          {{ state.worker.receive_error }}
        </p>
        <div class="delivery-stats">
          <div v-if="state.mode === 'long_polling'">
            <span>最近成功长轮询</span>
            <strong>{{
              state.worker.last_poll_success_at
                ? dateTime(state.worker.last_poll_success_at)
                : "尚无成功记录"
            }}</strong>
          </div>
          <div v-if="state.mode === 'webhook'">
            <span>最近成功入队回调</span>
            <strong>{{
              state.worker.last_webhook_received_at
                ? dateTime(state.worker.last_webhook_received_at)
                : "本进程尚未收到回调"
            }}</strong>
          </div>
        </div>
      </div>

      <div
        v-if="state.remote || state.queue"
        class="delivery-monitor"
        aria-label="消息处理状态"
      >
        <div class="delivery-monitor-heading">
          <strong>消息处理状态</strong><span>刷新查看最新状态</span>
        </div>
        <div class="delivery-stats">
          <div v-if="state.remote">
            <span>Telegram 待推送</span
            ><strong>{{ state.remote.pending_update_count ?? "—" }}</strong>
          </div>
          <div v-if="state.queue">
            <span>队列待处理</span
            ><strong>{{
              queueCount(
                state.queue.pending,
                state.queue.pending_capped,
                state.queue.available,
              )
            }}</strong>
          </div>
          <div v-if="state.queue">
            <span>正在处理</span
            ><strong>{{
              queueCount(
                state.queue.processing,
                state.queue.processing_capped,
                state.queue.available,
              )
            }}</strong>
          </div>
          <div
            v-if="state.queue"
            :class="{
              'delivery-stat-warning':
                state.queue.available !== false &&
                Number(state.queue.dead) > 0,
            }"
          >
            <span>失败待排查</span
            ><strong>{{
              queueCount(
                state.queue.dead,
                state.queue.dead_capped,
                state.queue.available,
              )
            }}</strong>
          </div>
        </div>
        <p
          v-if="
            state.queue?.available !== false &&
            state.queue &&
            Number(state.queue.pending) > 0
          "
          class="delivery-pending-age"
        >
          <el-icon><Clock /></el-icon>最早待处理消息已等待 {{ oldestPending }}
        </p>
      </div>
      <div
        v-if="state.remote?.last_error_message"
        class="delivery-remote-error"
        role="status"
      >
        <strong>Telegram 最近一次投递错误</strong>
        <p>{{ state.remote.last_error_message }}</p>
        <small>{{ latestRemoteError }} · 历史错误不一定代表当前仍有故障</small>
      </div>
      <p class="delivery-note">
        切换模式保留未处理消息；删除 Webhook 不会删除聊天记录。Webhook
        与长轮询不能同时接收同一机器人的消息。
      </p>
    </template>
    <p v-else-if="!loading" class="field-help">
      暂时无法读取接收配置，请刷新重试。
    </p>
  </section>
</template>

<style scoped>
.bot-delivery-panel {
  min-width: 0;
}
.delivery-heading {
  gap: 16px;
  align-items: flex-start;
}
.delivery-heading > div {
  min-width: 0;
}
.delivery-heading > .el-button {
  flex: 0 0 auto;
}
.delivery-mode {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 12px;
  padding: 18px;
  margin-bottom: 24px;
  border: 1px solid var(--line);
  border-radius: 14px;
  background: var(--surface-soft, var(--el-fill-color-light));
}
.delivery-mode-icon {
  display: grid;
  place-items: center;
  flex: 0 0 42px;
  width: 42px;
  height: 42px;
  border-radius: 12px;
  background: var(--el-color-primary-light-9);
  color: var(--el-color-primary);
  font-size: 21px;
}
.delivery-mode-copy {
  display: flex;
  flex: 1 1 180px;
  min-width: 0;
  flex-direction: column;
  gap: 5px;
}
.delivery-mode-copy strong {
  font-size: 15px;
}
.delivery-mode-copy span,
.delivery-connections > span {
  font-size: 12px;
  color: var(--muted);
  line-height: 1.6;
}
.delivery-form .el-form-item {
  margin-bottom: 20px;
}
.bot-delivery-panel .field-help {
  width: 100%;
  font-size: 12px;
  line-height: 1.75;
  margin: 8px 0 0;
  overflow-wrap: anywhere;
}
.delivery-connections {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 12px;
  width: 100%;
}
.delivery-connections .el-input-number {
  width: 160px;
  max-width: 100%;
}
.delivery-actions {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 12px;
}
.delivery-actions .el-button + .el-button {
  margin-left: 0;
}
.delivery-error {
  background: var(--el-color-danger-light-9);
  border: 1px solid var(--el-color-danger-light-7);
  border-radius: 10px;
  padding: 12px 14px;
  margin-bottom: 18px;
  color: var(--el-color-danger);
  font-size: 13px;
  line-height: 1.7;
  overflow-wrap: anywhere;
}
.delivery-details {
  border-top: 1px solid var(--line);
  margin-top: 24px;
  padding-top: 20px;
}
.delivery-details dl {
  display: grid;
  gap: 14px;
  margin: 0;
}
.delivery-details dl > div {
  display: grid;
  grid-template-columns: 135px minmax(0, 1fr);
  gap: 12px;
  align-items: start;
  font-size: 12px;
  line-height: 1.7;
}
.delivery-details dt {
  color: var(--muted);
}
.delivery-details dd {
  min-width: 0;
  margin: 0;
  overflow-wrap: anywhere;
}
.delivery-security {
  display: flex;
  align-items: center;
  gap: 6px;
}
.delivery-security .el-icon {
  flex: 0 0 auto;
}
.delivery-monitor {
  margin-top: 24px;
}
.delivery-receive .delivery-stats strong {
  font-size: 13px;
}
.delivery-monitor-heading {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 12px;
}
.delivery-monitor-heading strong {
  font-size: 13px;
}
.delivery-monitor-heading span {
  font-size: 11px;
  color: var(--muted);
}
.delivery-stats {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px;
}
.delivery-stats > div {
  min-width: 0;
  padding: 14px;
  border: 1px solid var(--line);
  border-radius: 11px;
}
.delivery-stats span {
  display: block;
  font-size: 11px;
  color: var(--muted);
  line-height: 1.5;
}
.delivery-stats strong {
  display: block;
  font-size: 23px;
  line-height: 1.4;
  font-variant-numeric: tabular-nums;
  margin-top: 4px;
  overflow-wrap: anywhere;
}
.delivery-stat-warning strong {
  color: var(--el-color-danger);
}
.delivery-pending-age {
  display: flex;
  align-items: center;
  gap: 6px;
  margin: 12px 0 0;
  font-size: 12px;
  color: var(--muted);
}
.delivery-remote-error {
  padding: 14px;
  margin-top: 18px;
  border: 1px solid var(--el-color-warning-light-5);
  background: var(--el-color-warning-light-9);
  border-radius: 10px;
  font-size: 12px;
  line-height: 1.7;
  overflow-wrap: anywhere;
}
.delivery-remote-error p {
  margin: 5px 0;
}
.delivery-remote-error small {
  color: var(--muted);
}
.delivery-note {
  margin: 20px 0 0;
  color: var(--muted);
  font-size: 12px;
  line-height: 1.8;
}
@media (max-width: 600px) {
  .delivery-heading {
    flex-wrap: wrap;
  }
  .delivery-details dl > div {
    grid-template-columns: minmax(0, 1fr);
    gap: 3px;
  }
  .delivery-actions {
    align-items: stretch;
  }
  .delivery-actions > .el-button {
    flex: 1 1 100%;
    min-width: 0;
  }
  .delivery-mode {
    padding: 14px;
  }
}
</style>
