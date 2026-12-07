"use client";

import { useState } from "react";
import { Loader2, RefreshCw } from "lucide-react";
import { Button, Dialog, Field, inputCls } from "@/components/ui";
import { useRefreshTemplates, useSetTemplateRepo } from "@/lib/queries";
import type { TemplateRepoConfig } from "@/lib/types";

// 实践库源配置：一个含 registry.yaml 的模板仓库（git url + branch）。
// 保存后立刻刷新一次快照；刷新失败会保留已保存的配置并显示错误，方便改地址重试。
export function PracticeSourceDialog({
  initial,
  onClose,
  onSaved,
}: {
  initial?: TemplateRepoConfig;
  onClose: () => void;
  onSaved?: () => void;
}) {
  const save = useSetTemplateRepo();
  const refresh = useRefreshTemplates();
  const [gitUrl, setGitUrl] = useState(initial?.git_url ?? "");
  const [branch, setBranch] = useState(initial?.branch || "main");
  const [err, setErr] = useState("");

  const busy = save.isPending || refresh.isPending;

  async function submit() {
    setErr("");
    try {
      await save.mutateAsync({ git_url: gitUrl.trim(), branch: branch.trim() || "main" });
      onSaved?.();
      await refresh.mutateAsync(undefined);
      onClose();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
  }

  return (
    <Dialog
      title="配置实践库源"
      onClose={onClose}
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            取消
          </Button>
          <Button onClick={submit} disabled={busy || !gitUrl.trim()}>
            {busy ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <RefreshCw className="h-3.5 w-3.5" />}
            保存并刷新
          </Button>
        </>
      }
    >
      <p className="text-xs leading-relaxed text-ink-3">
        填一个模板仓库地址（根目录需有 registry.yaml）。保存后会立即拉取一次，项目 / 小队 /
        工作流三处实践都从这个源读取。
      </p>
      <Field label="仓库地址" hint="支持 HTTPS 或 file:// 的 git 仓库">
        <input
          value={gitUrl}
          onChange={(e) => setGitUrl(e.target.value)}
          className={inputCls}
          placeholder="https://gitcode.com/Sinkear/workloop-case.git"
          autoFocus
        />
      </Field>
      <Field label="分支">
        <input
          value={branch}
          onChange={(e) => setBranch(e.target.value)}
          className={inputCls}
          placeholder="main"
        />
      </Field>
      {err && <p className="rounded-md border border-red-500/30 bg-red-500/10 px-2.5 py-2 text-xs text-red-300">{err}</p>}
    </Dialog>
  );
}
