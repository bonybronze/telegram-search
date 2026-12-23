<script setup lang="ts">
import { computed, nextTick, onMounted, reactive, ref } from "vue";
import { ElMessage, ElMessageBox } from "element-plus";
import { api, ApiError, query, dateTime } from "../lib/api";
import { useAuth } from "../lib/auth";
import { useLoad } from "../lib/load";
import {
  adModes,
  verificationModes,
  groupIdentity,
  groupWelcomeIssue,
} from "../lib/botSecurity";
import { Refresh } from "../lib/icons";
import IosIcon from "../components/IosIcon.vue";
import AdminIdColumn from "../components/AdminIdColumn.vue";
import AdminListFilter from "../components/AdminListFilter.vue";
import GroupAutomationManager from "../components/GroupAutomationManager.vue";
import GroupWelcomeEditor from "../components/GroupWelcomeEditor.vue";
import LoadError from "../components/LoadError.vue";

const auth = useAuth();
const read = (field: string) => auth.readField("bot_groups", field);
const write = (field: string) =>
  auth.can("bot_groups.update") && auth.writeField("bot_groups", field);
const filters = reactive({ id: "", q: "", page: 1 });
const { data, loading, error, load } = useLoad<any>(null, () =>
  api("/admin/api/bot-groups?" + query(filters)),
);
const open = ref(false),
  saving = ref(false),
  editing = ref(false);
const form = reactive<Record<string, any>>({});
const errors = ref<Record<string, string>>({});
const saveError = ref("");
const errorSummary = ref<HTMLElement>();
const current = ref<Record<string, any>>({});
const automationGroup = ref<Record<string, any>>();
const canManageAutomation = computed(() =>
  auth.hasPerm(["group_announcements.read", "group_replies.read"]),
);
const baseline = ref("");
const defaults: Record<string, any> = {
  search_enabled: 1,
  announcements_enabled: 0,
  keyword_replies_enabled: 0,
  announcement_limit: null,
  verify_mode: "inherit",
  ad_mode: "off",
  ad_keywords: "",
  allow_domains: "",
  flood_limit: 0,
  message_max_chars: 200,
  message_max_lines: 0,
  block_media: 0,
  block_forwards: 0,
  block_link_buttons: 0,
  block_repeats: 0,
  cleanup_service_messages: 0,
  spam_enabled: 1,
  spam_ban_users: 0,
  spam_block_contacts: 1,
  spam_block_checklists: 1,
  spam_block_external_replies: 1,
  spam_keywords: "",
  join_verify_mode: "off",
  join_timeout_seconds: 180,
  join_max_attempts: 3,
  join_failure_action: "mute",
  welcome_enabled: 1,
  welcome_template: "",
};
const labels: Record<string, string> = {
  bot_id: "机器人 ID",
  chat_id: "Telegram 群 ID",
  inviter_id: "邀请人 ID",
  updated_by: "最近配置的 Telegram 用户 ID",
  status: "机器人群身份",
  search_ready: "搜索授权",
  search_enabled: "群搜索开关",
  spam_ban_users: "垃圾信息处理方式",
  missing_rights: "待补充权限",
  rights_checked_at: "最近权限检查",
  can_delete: "删除消息权限",
  can_restrict: "限制成员权限",
  blocked_count: "已删除消息数",
  created_at: "接入时间",
  updated_at: "最近更新",
};
const firstFields = [
  "search_enabled",
  "verify_mode",
  "ad_mode",
  "ad_keywords",
  "allow_domains",
  "flood_limit",
  "message_max_chars",
  "message_max_lines",
  "block_media",
  "block_forwards",
  "block_link_buttons",
  "block_repeats",
  "cleanup_service_messages",
];
const extraSwitches = [
  {
    key: "block_link_buttons",
    label: "拦截链接按钮",
    help: "删除带外部链接、登录或网页应用按钮的普通成员消息，避免按钮广告绕过文字检查。",
  },
  {
    key: "block_repeats",
    label: "独立拦截重复消息",
    help: "同一成员 30 秒内发送相同内容超过 3 次时删除；即使关闭防刷屏，也可单独启用。",
  },
  {
    key: "cleanup_service_messages",
    label: "清理进退群通知",
    help: "仅清理 Telegram 自动生成的加入、退出群通知，保留机器人欢迎语和新人验证。",
  },
];
const joinFields = [
  "join_verify_mode",
  "join_timeout_seconds",
  "join_max_attempts",
  "join_failure_action",
];
const spamSwitches = [
  {
    key: "spam_block_contacts",
    label: "一律拦截联系人名片",
    help: "默认开启。普通成员分享联系人名片后直接删除，不发送提示，也不触发搜索；正常分享的联系人同样会被删除。",
  },
  {
    key: "spam_block_checklists",
    label: "一律拦截任务清单",
    help: "默认开启。删除普通成员发送的全部任务清单，包括正常的协作事项。",
  },
  {
    key: "spam_block_external_replies",
    label: "一律拦截外部引用",
    help: "默认开启。删除普通成员引用其他聊天消息的内容，包括正常的跨群引用。",
  },
];
const spamFields = [
  "spam_enabled",
  "spam_ban_users",
  "spam_keywords",
  ...spamSwitches.map((item) => item.key),
  "last_block_reason",
  "last_blocked_at",
];
const hasMessageFields = computed(() => firstFields.some(read));
const hasJoinFields = computed(() => joinFields.some(read));
const hasSpamFields = computed(() => spamFields.some(read));
const automationSwitches = [
  { key: "announcements_enabled", label: "定时群发", help: "暂停后保留已配置的发送任务。" },
  { key: "keyword_replies_enabled", label: "关键词自动回复", help: "消息命中启用的规则时，机器人引用原消息回复。" },
];
const hasAutomationFields = computed(() =>
  read("announcement_limit") || automationSwitches.some(({ key }) => read(key)),
);
const spamControlsInactive = computed(
  () => read("spam_enabled") && Number(form.spam_enabled) !== 1,
);
const canSave = computed(() => Object.keys(form).some(write));
const joinEnabled = computed(
  () => form.join_verify_mode && form.join_verify_mode !== "off",
);
const rightsTimeFormat = new Intl.DateTimeFormat("zh-CN", {
  timeZone: "Asia/Shanghai",
  year: "numeric",
  month: "2-digit",
  day: "2-digit",
  hour: "2-digit",
  minute: "2-digit",
  hourCycle: "h23",
});
function groupFact(row: Record<string, any>, key: string) {
  const value = row[key];
  switch (key) {
    case "status":
      return groupIdentity[value] || value || "—";
    case "search_ready":
      return Number(value) === 1 ? "上次检查已授权" : "搜索暂不可用";
    case "search_enabled":
    case "spam_enabled":
      return Number(value) === 1 ? "已开启" : "已关闭";
    case "spam_ban_users":
      if (Number(value) !== 1) return "仅删除";
      return read("spam_enabled") && Number(row.spam_enabled) !== 1
        ? "删除并封禁（暂停）"
        : "删除并封禁";
    case "last_block_reason":
      return value || "暂无删除记录";
    case "last_blocked_at":
      return Number(value) > 0
        ? rightsTimeFormat.format(new Date(Number(value) * 1000))
        : "暂无删除记录";
    case "missing_rights":
      return value || "—";
    case "rights_checked_at":
      return Number(value) > 0
        ? rightsTimeFormat.format(new Date(Number(value) * 1000))
        : "尚未检查";
    case "can_delete":
    case "can_restrict":
      return value ? "已授权" : "未确认 / 无权限";
    default:
      return key.endsWith("_at") ? dateTime(value) : (value ?? "—");
  }
}
function search() {
  filters.page = 1;
  load();
}
function show(row: Record<string, any>, edit = false) {
  current.value = row;
  Object.keys(form).forEach((key) => delete form[key]);
  for (const key of Object.keys(defaults))
    if (read(key))
      form[key] = Object.hasOwn(row, key) ? row[key] : defaults[key];
  baseline.value = JSON.stringify(form);
  editing.value = edit;
  errors.value = {};
  saveError.value = "";
  open.value = true;
}
async function closeDrawer(done?: () => void) {
  if (saving.value) return;
  if (editing.value && JSON.stringify(form) !== baseline.value) {
    try {
      await ElMessageBox.confirm(
        "这次修改还没有保存，关闭后将丢弃。",
        "放弃本次修改？",
        {
          confirmButtonText: "放弃修改",
          cancelButtonText: "继续编辑",
          type: "warning",
        },
      );
    } catch {
      return;
    }
  }
  if (done) done();
  else open.value = false;
}
async function focusErrors() {
  await nextTick();
  errorSummary.value?.focus();
}
async function save() {
  if (saving.value || !canSave.value) return;
  errors.value = {};
  saveError.value = "";
  if (write("welcome_template")) {
    const text = String(form.welcome_template || "");
    const issue = groupWelcomeIssue(text);
    if (issue) {
      errors.value.welcome_template = issue;
      saveError.value = "请检查欢迎语模板后保存。";
      await focusErrors();
      return;
    }
  }
  if (write("spam_ban_users") && Object.hasOwn(form, "spam_ban_users")) {
    if (![0, 1].includes(Number(form.spam_ban_users))) {
      errors.value.spam_ban_users = "请选择是否同时封禁垃圾信息发送者。";
      saveError.value = "请检查垃圾信息处理方式后保存。";
      await focusErrors();
      return;
    }
    if (
      Number(form.spam_ban_users) === 1 &&
      Number(current.value.spam_ban_users) !== 1
    ) {
      try {
        await ElMessageBox.confirm(
          "垃圾拦截开启时，命中垃圾信息规则的超级群普通成员将被永久封禁，无法自行重新入群；需要群管理员在 Telegram 中手动解除。Telegram 在超级群封禁时还会清除该成员的历史消息，无法通过解封恢复。普通群执行移除，重新加入限制以 Telegram 为准，建议使用超级群。联系人名片等严格规则也包含在内，正常分享可能被误判。仅因字数、媒体等其他限制删除消息不会触发此封禁。",
          "开启删除并封禁？",
          {
            confirmButtonText: "确认开启",
            cancelButtonText: "继续检查规则",
            type: "warning",
            closeOnClickModal: false,
          },
        );
      } catch {
        return;
      }
    }
  }
  saving.value = true;
  try {
    await api(
      "/admin/api/bot-groups/" + current.value.id,
      auth.writable("bot_groups", form),
    );
    baseline.value = JSON.stringify(form);
    open.value = false;
    ElMessage.success("群设置已保存");
    await load();
  } catch (e) {
    saveError.value = (e as Error).message;
    if (e instanceof ApiError) errors.value = e.fields;
    await focusErrors();
  } finally {
    saving.value = false;
  }
}
onMounted(load);
</script>

<template>
  <div>
    <div class="page-heading">
      <div>
        <p class="eyebrow">GROUP PROTECTION</p>
        <h1>群组安全</h1>
        <p class="muted">从消息管理到新人欢迎，让每个群保持有序。</p>
      </div>
      <el-button :icon="Refresh" :disabled="loading" @click="load"
        >刷新</el-button
      >
    </div>
    <section class="panel group-instructions">
      <div class="group-guide-heading">
        <span><IosIcon name="group" /></span>
        <div>
          <strong>统一管理，按群设置</strong>
          <p>
            群搜索需要将机器人设为管理员，并授予删除消息、封禁成员、置顶消息这三项权限；不需要开启其他管理权限。
            群主、当前管理员及仍在群内的机器人邀请人可以使用
            <code>/groupsettings</code> 配置本群。关闭群搜索后，群管功能仍可使用。
          </p>
        </div>
      </div>
      <div class="group-guide-grid">
        <div>
          <strong>消息拦截</strong>
          <p>
            超长、媒体及转发规则命中后静默删除，不继续搜索。需要删除消息权限。
          </p>
        </div>
        <div>
          <strong>新人验证</strong>
          <p>未验证新人先禁言，再前往机器人私聊完成验证。需要限制成员权限。</p>
        </div>
        <div>
          <strong>专属欢迎</strong>
          <p>
            按群配置文字与动态标签，欢迎每位新成员。所有示例可在保存前预览。
          </p>
        </div>
      </div>
    </section>
    <section class="panel">
      <AdminListFilter
        :filter="filters"
        :keyword-visible="read('title') || read('chat_id')"
        placeholder="搜索群名称或 Telegram 群 ID"
        :loading="loading"
        @search="search"
        @reset="
          Object.assign(filters, { id: '', q: '', page: 1 });
          load();
        "
      />
      <LoadError v-if="error" :message="error" @retry="load" />
      <el-table
        v-else
        v-loading="loading"
        :data="data?.items || []"
        empty-text="尚未登记群组。将机器人加入群，或在已有群发送 /groupsettings。"
      >
        <AdminIdColumn />
        <el-table-column
          v-if="read('title')"
          prop="title"
          label="群名称"
          min-width="180"
          show-overflow-tooltip
        />
        <el-table-column
          v-if="read('chat_id')"
          prop="chat_id"
          label="Telegram 群 ID"
          min-width="160"
        />
        <el-table-column
          v-if="read('search_enabled')"
          label="群搜索"
          min-width="110"
        >
          <template #default="{ row }">
            <el-tag
              :type="Number(row.search_enabled) === 1 ? 'success' : 'info'"
              effect="plain"
              >{{ groupFact(row, "search_enabled") }}</el-tag
            >
          </template>
        </el-table-column>
        <el-table-column
          v-if="read('search_ready') || read('missing_rights')"
          label="搜索授权"
          min-width="176"
        >
          <template #default="{ row }">
            <div class="group-search-rights">
              <el-tag
                v-if="read('search_ready')"
                :type="Number(row.search_ready) === 1 ? 'success' : 'warning'"
                effect="plain"
                >{{ groupFact(row, "search_ready") }}</el-tag
              >
              <span
                v-if="read('missing_rights') && row.missing_rights"
                class="group-rights-summary"
                :title="row.missing_rights"
                >{{ row.missing_rights }}</span
              >
              <span
                v-else-if="!read('search_ready')"
                class="group-rights-summary"
                >—</span
              >
            </div>
          </template>
        </el-table-column>
        <el-table-column
          v-if="read('verify_mode')"
          label="搜索验证"
          min-width="140"
          ><template #default="{ row }">{{
            row.verify_mode === "inherit"
              ? "继承后台"
              : verificationModes[row.verify_mode] || "未设置"
          }}</template></el-table-column
        >
        <el-table-column
          v-if="read('join_verify_mode')"
          label="新人验证"
          min-width="150"
          ><template #default="{ row }"
            ><span
              class="policy-value"
              :class="{ enabled: row.join_verify_mode !== 'off' }"
              >{{ verificationModes[row.join_verify_mode] || "不验证" }}</span
            ></template
          ></el-table-column
        >
        <el-table-column
          v-if="read('message_max_chars')"
          label="消息字数"
          min-width="120"
          ><template #default="{ row }">{{
            Number(row.message_max_chars) > 0
              ? `${row.message_max_chars} 字以内`
              : "不限字数"
          }}</template></el-table-column
        >
        <el-table-column v-if="read('ad_mode')" label="广告拦截" min-width="135"
          ><template #default="{ row }">{{
            adModes[row.ad_mode]
          }}</template></el-table-column
        >
        <el-table-column
          v-if="
            read('spam_enabled') ||
            read('spam_ban_users') ||
            read('last_block_reason')
          "
          label="垃圾信息处理"
          min-width="180"
        >
          <template #default="{ row }">
            <div class="group-search-rights">
              <el-tag
                v-if="read('spam_enabled')"
                :type="Number(row.spam_enabled) === 1 ? 'success' : 'info'"
                effect="plain"
                >{{ groupFact(row, "spam_enabled") }}</el-tag
              >
              <el-tag
                v-if="read('spam_ban_users')"
                :type="
                  Number(row.spam_ban_users) === 1 &&
                  (!read('spam_enabled') || Number(row.spam_enabled) === 1)
                    ? 'warning'
                    : 'info'
                "
                effect="plain"
                >{{ groupFact(row, "spam_ban_users") }}</el-tag
              >
              <span
                v-if="read('last_block_reason')"
                class="group-rights-summary"
                :title="groupFact(row, 'last_block_reason')"
                >{{ groupFact(row, "last_block_reason") }}</span
              >
            </div>
          </template>
        </el-table-column>
        <el-table-column
          v-if="read('can_delete') || read('can_restrict')"
          label="机器人权限"
          min-width="150"
          ><template #default="{ row }"
            ><div class="group-permission-tags">
              <el-tag
                v-if="read('can_delete')"
                :type="row.can_delete ? 'success' : 'info'"
                effect="plain"
                >删消息{{ row.can_delete ? "已授权" : "未授权" }}</el-tag
              >
              <el-tag
                v-if="read('can_restrict')"
                :type="row.can_restrict ? 'success' : 'info'"
                effect="plain"
                >限制成员{{ row.can_restrict ? "已授权" : "未授权" }}</el-tag
              >
            </div></template
          ></el-table-column
        >
        <el-table-column
          v-if="read('blocked_count')"
          prop="blocked_count"
          label="已删除"
          width="95"
        />
        <el-table-column label="操作" fixed="right" :width="canManageAutomation ? 180 : 140"
          ><template #default="{ row }"
            ><div class="group-actions">
              <el-button link @click="show(row)">查看</el-button
              ><el-button
                v-if="auth.can('bot_groups.update')"
                link
                type="primary"
                @click="show(row, true)"
                >编辑</el-button
              >
              <el-button
                v-if="canManageAutomation"
                link
                type="primary"
                @click="automationGroup = row"
                >自动化</el-button
              >
            </div></template
          ></el-table-column
        >
      </el-table>
      <el-pagination
        v-if="data?.total"
        v-model:current-page="filters.page"
        :total="data.total"
        :page-size="20"
        :pager-count="5"
        layout="prev, pager, next"
        @current-change="load"
      />
    </section>
    <GroupAutomationManager
      v-if="automationGroup"
      :group-id="Number(automationGroup.id)"
      :group-title="read('title') ? String(automationGroup.title || '') : ''"
      @closed="automationGroup = undefined"
      @changed="load"
    />
    <el-drawer
      v-model="open"
      :title="`${editing ? '编辑群设置' : '群设置详情'} · #${current.id}`"
      size="min(760px, 100vw)"
      class="group-security-drawer"
      :close-on-click-modal="false"
      :close-on-press-escape="!saving"
      :show-close="!saving"
      :before-close="closeDrawer"
    >
      <div class="group-drawer-intro">
        <span class="group-drawer-icon"><IosIcon name="group" /></span>
        <div>
          <h2>{{ read("title") ? current.title : `群组 #${current.id}` }}</h2>
          <p>
            {{
              editing
                ? "修改后保存，仅影响当前群组。"
                : "当前群组的策略和机器人权限。"
            }}
          </p>
        </div>
      </div>
      <el-alert
        v-if="read('search_ready') && Number(current.search_ready) !== 1 && (!read('search_enabled') || Number(current.search_enabled) === 1)"
        title="群搜索暂不可用"
        description="请在 Telegram 群中将机器人设置为管理员，并授予删除消息、封禁成员、置顶消息这三项权限，再点击管理面板的“重新检查权限”。其他管理员权限不需要开启。"
        type="warning"
        :closable="false"
        show-icon
      />
      <details class="group-details">
        <summary>群资料与权限状态</summary>
        <dl class="group-facts">
          <template v-for="(label, key) in labels" :key="key"
            ><template v-if="read(key)">
              <dt>{{ label }}</dt>
              <dd>
                {{ groupFact(current, key) }}
              </dd>
            </template></template
          >
        </dl>
      </details>
      <el-alert
        v-if="read('last_error') && current.last_error"
        :title="current.last_error"
        type="warning"
        :closable="false"
        show-icon
      />
      <el-form
        label-position="top"
        :disabled="saving || !editing"
        @submit.prevent="save"
      >
        <div
          v-if="saveError"
          ref="errorSummary"
          class="form-alert group-error-summary"
          role="alert"
          tabindex="-1"
        >
          <strong>{{ saveError }}</strong>
          <ul v-if="Object.keys(errors).length">
            <li v-for="(message, field) in errors" :key="field">
              <a :href="`#group-${String(field).replaceAll('_', '-')}`">{{
                message
              }}</a>
            </li>
          </ul>
        </div>
        <section v-if="hasAutomationFields" class="group-policy-section">
          <div class="group-section-heading">
            <span><IosIcon name="clock" /></span>
            <div>
              <h3>群管自动化</h3>
              <p>这两项功能可在关闭群搜索时独立运行。</p>
            </div>
          </div>
          <template v-for="item in automationSwitches" :key="item.key">
            <el-form-item
              v-if="read(item.key)"
              :label="item.label"
              :for="`group-${item.key.replaceAll('_', '-')}`"
              :error="errors[item.key]"
              class="group-switch-item"
            >
              <el-switch
                :id="`group-${item.key.replaceAll('_', '-')}`"
                v-model="form[item.key]"
                :active-value="1"
                :inactive-value="0"
                :disabled="!write(item.key)"
              />
              <span class="field-help">{{ item.help }}</span>
            </el-form-item>
          </template>
          <el-form-item
            v-if="read('announcement_limit')"
            label="本群定时任务额度"
            for="group-announcement-limit"
            :error="errors.announcement_limit"
          >
            <el-input-number
              id="group-announcement-limit"
              :model-value="form.announcement_limit"
              :min="0"
              :max="100"
              :precision="0"
              controls-position="right"
              placeholder="继承全站额度"
              :disabled="!write('announcement_limit')"
              @update:model-value="form.announcement_limit = $event ?? null"
            />
            <el-button
              v-if="write('announcement_limit') && form.announcement_limit != null"
              class="group-inherit-quota"
              link
              type="primary"
              @click="form.announcement_limit = null"
            >恢复继承</el-button>
            <span class="field-help">留空使用全站免费额度，0 表示不可新增任务。暂停发送请关闭定时群发。</span>
          </el-form-item>
        </section>
        <section v-if="hasMessageFields" class="group-policy-section">
          <div class="group-section-heading">
            <span><IosIcon name="settings" /></span>
            <div>
              <h3>搜索与消息拦截</h3>
              <p>设置允许的内容和搜索前的验证方式。</p>
            </div>
          </div>
          <el-form-item
            v-if="read('search_enabled')"
            label="允许本群搜索"
            for="group-search-enabled"
            :error="errors.search_enabled"
            class="group-switch-item"
          >
            <el-switch
              id="group-search-enabled"
              v-model="form.search_enabled"
              :active-value="1"
              :inactive-value="0"
              :disabled="!write('search_enabled')"
              aria-label="允许本群搜索"
            />
            <p class="field-help">
              关闭后仅停止本群关键词搜索与搜索结果按钮，不影响私聊搜索、群管理、欢迎语和新人验证；开启后需具备搜索所需的管理员权限。
            </p>
          </el-form-item>
          <el-form-item
            v-if="read('verify_mode')"
            label="本群搜索验证"
            for="group-verify-mode"
            :error="errors.verify_mode"
          >
            <el-select
              id="group-verify-mode"
              v-model="form.verify_mode"
              :disabled="!write('verify_mode')"
              ><el-option value="inherit" label="继承总后台" /><el-option
                v-for="(label, key) in verificationModes"
                :key="key"
                :value="key"
                :label="label"
            /></el-select>
            <p class="field-help">
              后台关闭群自主配置时，以后台策略为准；此项与新人入群验证分别设置。
            </p>
          </el-form-item>
          <div class="group-control-grid">
            <el-form-item
              v-if="read('message_max_chars')"
              label="单条消息最多字数"
              for="group-message-max-chars"
              :error="errors.message_max_chars"
            >
              <el-input-number
                id="group-message-max-chars"
                v-model="form.message_max_chars"
                :min="0"
                :max="4096"
                :precision="0"
                controls-position="right"
                :disabled="!write('message_max_chars')"
              />
              <p class="field-help">
                默认 200 字；超长消息独立按广告拦截，不依赖关键词，静默删除且不回复、不搜索。设为
                0 可关闭本群字数上限。
              </p>
            </el-form-item>
            <el-form-item
              v-if="read('message_max_lines')"
              label="单条消息最多行数"
              for="group-message-max-lines"
              :error="errors.message_max_lines"
            >
              <el-input-number
                id="group-message-max-lines"
                v-model="form.message_max_lines"
                :min="0"
                :max="100"
                :precision="0"
                controls-position="right"
                :disabled="!write('message_max_lines')"
              />
              <p class="field-help">
                0 为关闭。按消息中的实际换行计数，超过上限静默删除。
              </p>
            </el-form-item>
            <el-form-item
              v-if="read('flood_limit')"
              label="每人 10 秒内消息上限"
              for="group-flood-limit"
              :error="errors.flood_limit"
            >
              <el-input-number
                id="group-flood-limit"
                v-model="form.flood_limit"
                :min="0"
                :max="30"
                :precision="0"
                controls-position="right"
                :disabled="!write('flood_limit')"
              />
              <p class="field-help">
                0 为关闭，开启填写 4–30；同文 30 秒内超过 3 条也会删除。
              </p>
            </el-form-item>
          </div>
          <div
            v-if="
              read('block_media') ||
              read('block_forwards') ||
              extraSwitches.some((item) => read(item.key))
            "
            class="group-switch-list"
          >
            <el-form-item
              v-if="read('block_media')"
              label="拦截媒体消息"
              for="group-block-media"
              :error="errors.block_media"
              class="group-switch-item"
            >
              <el-switch
                id="group-block-media"
                v-model="form.block_media"
                :active-value="1"
                :inactive-value="0"
                :disabled="!write('block_media')"
                aria-label="拦截媒体消息"
              />
              <p class="field-help">
                包括图片、视频、文件、语音、贴纸，以及联系人、位置、投票等非文字内容。
              </p>
            </el-form-item>
            <el-form-item
              v-if="read('block_forwards')"
              label="拦截转发消息"
              for="group-block-forwards"
              :error="errors.block_forwards"
              class="group-switch-item"
            >
              <el-switch
                id="group-block-forwards"
                v-model="form.block_forwards"
                :active-value="1"
                :inactive-value="0"
                :disabled="!write('block_forwards')"
                aria-label="拦截转发消息"
              />
              <p class="field-help">
                拦截带转发来源的普通成员消息。群管理员免拦截。
              </p>
            </el-form-item>
            <template v-for="item in extraSwitches" :key="item.key">
              <el-form-item
                v-if="read(item.key)"
                :label="item.label"
                :for="`group-${item.key.replaceAll('_', '-')}`"
                :error="errors[item.key]"
                class="group-switch-item"
              >
                <el-switch
                  :id="`group-${item.key.replaceAll('_', '-')}`"
                  v-model="form[item.key]"
                  :active-value="1"
                  :inactive-value="0"
                  :disabled="!write(item.key)"
                  :aria-label="item.label"
                />
                <p class="field-help">{{ item.help }}</p>
              </el-form-item>
            </template>
          </div>
          <el-form-item
            v-if="read('ad_mode')"
            label="广告拦截规则"
            for="group-ad-mode"
            :error="errors.ad_mode"
          >
            <el-select
              id="group-ad-mode"
              v-model="form.ad_mode"
              :disabled="!write('ad_mode')"
              ><el-option
                v-for="(label, key) in adModes"
                :key="key"
                :value="key"
                :label="label"
            /></el-select>
          </el-form-item>
          <div class="group-control-grid">
            <el-form-item
              v-if="read('ad_keywords')"
              label="广告关键词"
              for="group-ad-keywords"
              :error="errors.ad_keywords"
            >
              <el-input
                id="group-ad-keywords"
                v-model="form.ad_keywords"
                type="textarea"
                :rows="3"
                :maxlength="2000"
                :disabled="!write('ad_keywords')"
                placeholder="每行一个词，2–60 字，最多 50 行"
              />
              <p class="field-help">关键词规则开启后，按包含关系匹配。</p>
            </el-form-item>
            <el-form-item
              v-if="read('allow_domains')"
              label="允许的链接域名"
              for="group-allow-domains"
              :error="errors.allow_domains"
            >
              <el-input
                id="group-allow-domains"
                v-model="form.allow_domains"
                type="textarea"
                :rows="3"
                :maxlength="2000"
                :disabled="!write('allow_domains')"
                placeholder="每行一个域名，如 example.com"
              />
              <p class="field-help">
                含子域名；允许 t.me 会放行所有 Telegram 链接。
              </p>
            </el-form-item>
          </div>
          <p class="group-policy-note">
            <IosIcon
              name="lock"
            />删除后不可恢复。无法确认发送者身份时不删除消息，也不触发搜索。
          </p>
        </section>
        <section v-if="hasSpamFields" class="group-policy-section">
          <div class="group-section-heading">
            <span><IosIcon name="lock" /></span>
            <div>
              <h3>垃圾信息自动删除</h3>
              <p>
                垃圾识别与严格拦截默认开启；可按群选择仅删除，或删除并封禁发送者。
              </p>
            </div>
          </div>
          <div
            v-if="read('can_delete') && !current.can_delete"
            class="group-permission-notice"
          >
            <IosIcon name="lock" />
            <span
              >请先为机器人授予「删除消息」权限，自动删除规则才能执行。</span
            >
          </div>
          <el-form-item
            v-if="read('spam_enabled')"
            label="开启垃圾信息自动删除"
            for="group-spam-enabled"
            :error="errors.spam_enabled"
          >
            <el-switch
              id="group-spam-enabled"
              v-model="form.spam_enabled"
              :active-value="1"
              :inactive-value="0"
              :disabled="!write('spam_enabled')"
              aria-label="开启垃圾信息自动删除"
            />
            <p class="field-help">
              默认开启。结合消息形式、推广内容与引流特征识别垃圾信息；命中后直接删除，不发送提示或搜索结果。群主和管理员免拦截。
            </p>
          </el-form-item>
          <el-form-item
            v-if="read('spam_ban_users')"
            label="删除垃圾信息同时封禁发送者"
            for="group-spam-ban-users"
            :error="errors.spam_ban_users"
          >
            <el-switch
              id="group-spam-ban-users"
              v-model="form.spam_ban_users"
              :active-value="1"
              :inactive-value="0"
              :disabled="
                !write('spam_ban_users') ||
                (spamControlsInactive && Number(form.spam_ban_users) !== 1)
              "
              aria-label="删除垃圾信息同时封禁发送者"
              aria-describedby="group-spam-ban-users-help"
            />
            <p id="group-spam-ban-users-help" class="field-help">
              默认关闭。仅对命中垃圾信息规则的普通成员生效；仅因字数、媒体等其他限制删除消息，以及清理进退群通知，不会触发封禁。群主和管理员免拦截；以频道或群身份发送的消息不按代发用户身份封禁。
            </p>
            <p class="field-help">
              需要机器人拥有「删除消息」和「限制成员」权限。关闭垃圾拦截会暂停此功能，但保留这里的选择。
            </p>
            <el-alert
              v-if="Number(form.spam_ban_users) === 1"
              class="group-ban-warning"
              title="超级群永久封禁，请核对垃圾信息规则"
              description="联系人名片等严格规则同样适用，正常分享也可能被拦截。超级群成员被封禁后无法自行重新入群，需群管理员在 Telegram 中手动解除；关闭此开关不会解除已有封禁。超级群封禁还会清除该成员的历史消息，解封不会恢复消息。普通群执行移除，重新加入限制以 Telegram 为准，建议使用超级群。"
              type="warning"
              :closable="false"
              show-icon
            />
            <p
              v-if="
                Number(form.spam_ban_users) === 1 &&
                read('can_restrict') &&
                !current.can_restrict
              "
              class="field-help"
            >
              尚未确认「限制成员」权限，请在 Telegram 中授权后再保存。
            </p>
          </el-form-item>
          <div
            v-if="spamSwitches.some((item) => read(item.key))"
            class="group-switch-list"
          >
            <div class="group-spam-heading">
              <strong>严格拦截选项</strong>
              <p class="field-help">
                以下三项默认全部开启，仅在自动删除开启时生效；可按群调整，该类型的正常消息也会被删除。
              </p>
            </div>
            <template v-for="item in spamSwitches" :key="item.key">
              <el-form-item
                v-if="read(item.key)"
                :label="item.label"
                :for="`group-${item.key.replaceAll('_', '-')}`"
                :error="errors[item.key]"
                class="group-switch-item"
              >
                <el-switch
                  :id="`group-${item.key.replaceAll('_', '-')}`"
                  v-model="form[item.key]"
                  :active-value="1"
                  :inactive-value="0"
                  :disabled="!write(item.key) || spamControlsInactive"
                  :aria-label="item.label"
                />
                <p class="field-help">{{ item.help }}</p>
              </el-form-item>
            </template>
          </div>
          <el-form-item
            v-if="read('spam_keywords')"
            label="自定义垃圾信息关键词"
            for="group-spam-keywords"
            :error="errors.spam_keywords"
          >
            <el-input
              id="group-spam-keywords"
              v-model="form.spam_keywords"
              type="textarea"
              :rows="4"
              :maxlength="2000"
              show-word-limit
              :disabled="!write('spam_keywords') || spamControlsInactive"
              placeholder="每行一个关键词，2–60 字，最多 50 行"
            />
            <p class="field-help">
              自动删除开启后，命中任一关键词即拦截。建议填写明确的广告短语，避免使用容易误伤正常交流的常见词。
            </p>
          </el-form-item>
          <div
            v-if="read('last_block_reason') || read('last_blocked_at')"
            class="group-spam-record"
          >
            <strong>最近一次删除</strong>
            <dl class="group-facts">
              <template v-if="read('last_block_reason')">
                <dt>删除原因</dt>
                <dd>{{ groupFact(current, "last_block_reason") }}</dd>
              </template>
              <template v-if="read('last_blocked_at')">
                <dt>删除时间</dt>
                <dd>{{ groupFact(current, "last_blocked_at") }}</dd>
              </template>
            </dl>
          </div>
        </section>
        <section v-if="hasJoinFields" class="group-policy-section">
          <div class="group-section-heading">
            <span><IosIcon name="lock" /></span>
            <div>
              <h3>新人入群验证</h3>
              <p>先限制发言，通过验证后恢复群默认发言权限。</p>
            </div>
          </div>
          <div
            v-if="read('can_restrict') && !current.can_restrict"
            class="group-permission-notice"
          >
            <IosIcon name="lock" /><span
              >尚未确认「限制成员」权限。请先在 Telegram
              为机器人授权，验证策略才能执行。</span
            >
          </div>
          <el-form-item
            v-if="read('join_verify_mode')"
            label="新人验证方式"
            for="group-join-verify-mode"
            :error="errors.join_verify_mode"
          >
            <el-select
              id="group-join-verify-mode"
              v-model="form.join_verify_mode"
              :disabled="!write('join_verify_mode')"
              ><el-option
                v-for="(label, key) in verificationModes"
                :key="key"
                :value="key"
                :label="label"
            /></el-select>
            <p class="field-help">
              群里提供私聊入口，新人在机器人私聊中完成验证；图片文字与算式答案也在私聊输入，不受群禁言影响。点击确认仅适合轻量防刷。
            </p>
          </el-form-item>
          <div
            v-if="joinEnabled || !read('join_verify_mode')"
            class="group-control-grid"
          >
            <el-form-item
              v-if="read('join_timeout_seconds')"
              label="验证时限（秒）"
              for="group-join-timeout-seconds"
              :error="errors.join_timeout_seconds"
            >
              <el-input-number
                id="group-join-timeout-seconds"
                v-model="form.join_timeout_seconds"
                :min="30"
                :max="3600"
                :precision="0"
                controls-position="right"
                :disabled="!write('join_timeout_seconds')"
              />
            </el-form-item>
            <el-form-item
              v-if="read('join_max_attempts')"
              label="最多答错次数"
              for="group-join-max-attempts"
              :error="errors.join_max_attempts"
            >
              <el-input-number
                id="group-join-max-attempts"
                v-model="form.join_max_attempts"
                :min="1"
                :max="10"
                :precision="0"
                controls-position="right"
                :disabled="!write('join_max_attempts')"
              />
            </el-form-item>
            <el-form-item
              v-if="read('join_failure_action')"
              label="超时或验证失败后"
              for="group-join-failure-action"
              :error="errors.join_failure_action"
              class="group-full-width"
            >
              <el-select
                id="group-join-failure-action"
                v-model="form.join_failure_action"
                :disabled="!write('join_failure_action')"
                ><el-option
                  value="mute"
                  label="继续禁言，等待管理员处理" /><el-option
                  value="kick"
                  label="移出群组"
              /></el-select>
              <p class="field-help">
                {{
                  form.join_failure_action === "kick"
                    ? "达到失败条件会移出新人，请确认群规则允许这样处理。"
                    : "失败后保留群成员身份，管理员可在 Telegram 手动解除禁言。"
                }}
              </p>
            </el-form-item>
          </div>
        </section>
        <section
          v-if="read('welcome_enabled') || read('welcome_template')"
          class="group-policy-section"
        >
          <div class="group-section-heading">
            <span><IosIcon name="telegram" /></span>
            <div>
              <h3>欢迎语模板</h3>
              <p>新人入群时发送，使用本群自己的欢迎方式。</p>
            </div>
          </div>
          <el-form-item
            v-if="read('welcome_enabled')"
            label="发送入群欢迎语"
            for="group-welcome-enabled"
            :error="errors.welcome_enabled"
          >
            <el-switch
              id="group-welcome-enabled"
              v-model="form.welcome_enabled"
              :active-value="1"
              :inactive-value="0"
              :disabled="!write('welcome_enabled')"
              aria-label="发送入群欢迎语"
            />
            <p class="field-help">
              开启新人验证时，欢迎消息附验证入口；关闭欢迎语仍会发送必要的验证通知。
            </p>
          </el-form-item>
          <GroupWelcomeEditor
            v-if="read('welcome_template')"
            :key="current.id"
            v-model="form.welcome_template"
            :disabled="saving || !editing || !write('welcome_template')"
            :error="errors.welcome_template"
            :chat-title="read('title') ? current.title : undefined"
          />
        </section>
      </el-form>
      <template #footer
        ><div class="group-footer">
          <span v-if="editing && !canSave" class="field-help"
            >当前角色没有可编辑字段</span
          ><el-button :disabled="saving" @click="closeDrawer()">{{
            editing ? "取消" : "关闭"
          }}</el-button
          ><el-button
            v-if="editing && canSave"
            type="primary"
            :loading="saving"
            @click="save"
            >保存群设置</el-button
          >
        </div></template
      >
    </el-drawer>
  </div>
</template>

<style scoped>
.group-instructions {
  margin-bottom: 24px;
}
.group-guide-heading,
.group-drawer-intro,
.group-section-heading {
  display: flex;
  align-items: center;
  gap: 16px;
}
.group-guide-heading > span,
.group-drawer-icon,
.group-section-heading > span {
  display: grid;
  place-items: center;
  flex: 0 0 auto;
  width: 44px;
  height: 44px;
  border-radius: 12px;
  color: var(--primary);
  background: var(--primary-soft);
  font-size: 23px;
}
.group-guide-heading p,
.group-guide-grid p,
.group-drawer-intro p,
.group-section-heading p {
  margin: 8px 0 0;
  font-size: 13px;
  line-height: 1.8;
  color: var(--muted);
}
.group-guide-heading code {
  color: var(--deep);
  overflow-wrap: anywhere;
}
.group-guide-grid {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 24px;
  margin-top: 24px;
  padding-top: 24px;
  border-top: 1px solid var(--line);
}
.group-guide-grid strong {
  font-size: 14px;
}
.group-actions,
.group-footer {
  display: flex;
  gap: 12px;
}
.group-actions .el-button + .el-button,
.group-footer .el-button + .el-button {
  margin-left: 0;
}
.group-inherit-quota {
  margin-left: 12px;
}
.group-permission-tags {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  padding: 8px 0;
}
.group-search-rights {
  display: grid;
  justify-items: start;
  gap: 6px;
  min-width: 0;
}
.group-rights-summary {
  display: block;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--muted);
  font-size: 12px;
}
.policy-value {
  color: var(--muted);
}
.policy-value.enabled {
  color: var(--primary);
}
.group-drawer-intro {
  margin-bottom: 24px;
}
.group-drawer-intro > div {
  min-width: 0;
}
.group-drawer-intro h2 {
  margin: 0;
  font-size: 20px;
  overflow-wrap: anywhere;
}
.group-details {
  border: 1px solid var(--line);
  border-radius: 12px;
  padding: 16px;
  margin-bottom: 24px;
}
.group-details summary {
  cursor: pointer;
  min-height: 28px;
  color: var(--muted);
  font-size: 14px;
}
.group-details[open] summary {
  margin-bottom: 20px;
}
.group-facts {
  display: grid;
  grid-template-columns: minmax(110px, 1fr) minmax(0, 1.4fr);
  gap: 12px 16px;
  margin: 0;
  font-size: 13px;
  line-height: 1.6;
}
.group-facts dt {
  color: var(--muted);
}
.group-facts dd {
  margin: 0;
  overflow-wrap: anywhere;
}
.group-policy-section {
  border: 1px solid var(--line);
  border-radius: 16px;
  padding: 24px;
  margin-bottom: 24px;
}
.group-section-heading {
  margin-bottom: 24px;
  align-items: flex-start;
}
.group-section-heading h3 {
  margin: 0;
  font-size: 17px;
  color: var(--ink);
}
.group-section-heading p {
  margin-top: 6px;
}
.group-control-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  column-gap: 24px;
}
.group-full-width {
  grid-column: 1/-1;
}
.group-control-grid :deep(.el-input-number) {
  width: 100%;
}
.field-help {
  width: 100%;
  color: var(--muted);
  font-size: 13px;
  line-height: 1.7;
  margin: 8px 0 0;
}
.group-switch-list {
  background: var(--canvas, #f5f8fc);
  border: 1px solid var(--line);
  padding: 20px;
  border-radius: 12px;
  margin-bottom: 24px;
}
.group-switch-item:last-child {
  margin-bottom: 0;
}
.group-spam-heading {
  margin-bottom: 20px;
}
.group-spam-heading strong,
.group-spam-record > strong {
  font-size: 14px;
  color: var(--ink);
}
.group-spam-record {
  border-top: 1px solid var(--line);
  padding-top: 20px;
}
.group-ban-warning {
  width: 100%;
  margin-top: 12px;
}
.group-spam-record > strong {
  display: block;
  margin-bottom: 16px;
}
.group-policy-note,
.group-permission-notice {
  display: flex;
  align-items: flex-start;
  gap: 8px;
  color: var(--muted);
  font-size: 13px;
  line-height: 1.7;
  margin: 0;
}
.group-policy-note .tg-ios-icon,
.group-permission-notice .tg-ios-icon {
  flex-shrink: 0;
  margin-top: 3px;
}
.group-permission-notice {
  background: var(--primary-soft);
  border-radius: 10px;
  padding: 16px;
  margin-bottom: 24px;
  color: var(--deep);
}
.group-footer {
  align-items: center;
  justify-content: flex-end;
}
.group-error-summary {
  margin-bottom: 24px;
}
.group-error-summary ul {
  margin: 8px 0 0;
  padding-left: 20px;
}
.group-error-summary a {
  color: inherit;
  text-decoration: underline;
}
.el-alert {
  margin-bottom: 24px;
}
.el-pagination {
  margin-top: 24px;
  justify-content: flex-end;
}
@media (max-width: 900px) {
  .group-guide-grid {
    grid-template-columns: 1fr;
    gap: 20px;
  }
}
@media (max-width: 600px) {
  .group-policy-section {
    padding: 20px 16px;
  }
  .group-control-grid {
    grid-template-columns: 1fr;
  }
  .group-switch-list {
    padding: 16px;
  }
  .group-actions .el-button,
  .group-footer .el-button {
    min-height: 44px;
  }
  .group-footer .el-button {
    flex: 1;
  }
  .group-facts {
    grid-template-columns: minmax(0, 1fr);
    gap: 6px;
  }
  .group-facts dd {
    margin-bottom: 10px;
  }
  .group-footer {
    flex-wrap: wrap;
  }
}
</style>
<style>
.group-security-drawer {
  max-width: 100vw;
}
@media (max-width: 600px) {
  .group-security-drawer .el-drawer__body {
    padding: 16px;
  }
}
</style>
