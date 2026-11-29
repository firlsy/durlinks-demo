#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""远程单二进制部署：SFTP 上传 -> sha256 校验 -> 原子替换 -> systemd 重启 -> 健康检查（失败自动回滚）。

设计原则（都是踩过坑换来的）：
1. 大文件只用 SFTP，绝不用 `exec cat > file`（通道会被远端提前关闭）。
2. 临时文件带唯一后缀，避免与残留/并发部署撞名。
3. 本地与远端 sha256 一致就跳过，幂等且不打断服务。
4. 只在 sha 校验通过后 mv，替换失败时保留旧文件可回滚。
5. 健康检查不过就自动回滚，不把线上留在半死状态。
6. 全程打印带耗时的步骤，方便事后复盘。

用法示例：
    python remote_deploy.py --binary dist/myapp-linux-amd64 \
        --env-file secrets.env --remote-dir /opt/myapp \
        --service myapp --health http://127.0.0.1:8080/
"""
import argparse
import hashlib
import io
import os
import re
import sys
import time

try:
    import paramiko
except ImportError:
    sys.exit("需要 paramiko：python -m pip install paramiko")

if hasattr(sys.stdout, "reconfigure"):
    sys.stdout.reconfigure(encoding="utf-8", errors="replace")


# ---------------------------------------------------------------- 基础设施

def log(msg, mark="·"):
    print(f"[{time.strftime('%H:%M:%S')}] {mark} {msg}", flush=True)


def parse_env(path):
    data = {}
    if not path or not os.path.isfile(path):
        return data
    with open(path, encoding="utf-8-sig", errors="replace") as fh:
        for line in fh:
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            key, val = line.split("=", 1)
            data[key.strip()] = val.strip().strip('"').strip("'")
    return data


def sha256_file(path, chunk=1 << 20):
    digest = hashlib.sha256()
    with open(path, "rb") as fh:
        while True:
            block = fh.read(chunk)
            if not block:
                break
            digest.update(block)
    return digest.hexdigest()


def connect(args):
    kwargs = dict(
        hostname=args.host,
        port=args.ssh_port,
        username=args.user,
        timeout=args.connect_timeout,
        banner_timeout=args.connect_timeout,
        auth_timeout=args.connect_timeout,
        # 不翻本地 ~/.ssh 下的默认密钥，也不碰 ssh-agent：
        # 认证方式由参数决定，避免误读无关的私钥文件。
        look_for_keys=False,
        allow_agent=False,
    )
    if args.key_file:
        kwargs["key_filename"] = args.key_file
    else:
        kwargs["password"] = args.password
    client = paramiko.SSHClient()
    client.set_missing_host_key_policy(paramiko.AutoAddPolicy())
    client.connect(**kwargs)
    return client


def run(client, cmd, timeout=120):
    """执行一条远端命令，返回 (退出码, stdout, stderr)。"""
    stdin, stdout, stderr = client.exec_command(cmd, timeout=timeout)
    out = stdout.read().decode("utf-8", "replace")
    err = stderr.read().decode("utf-8", "replace")
    code = stdout.channel.recv_exit_status()
    return code, out, err


def upload(client, local, remote, timeout=1800):
    """SFTP 上传；返回耗时秒数。"""
    sftp = client.open_sftp()
    try:
        sftp.get_channel().settimeout(timeout)
        started = time.time()
        sftp.put(local, remote, confirm=True)
        return time.time() - started
    finally:
        sftp.close()


# ---------------------------------------------------------------- 部署步骤

def remote_sha(client, path):
    code, out, _ = run(client, f"sha256sum '{path}' 2>/dev/null | cut -d' ' -f1")
    if code != 0:
        return ""
    return out.strip()


def service_binary(client, service):
    """从 systemd 单元里读出服务真正的可执行文件路径。

    这是必须的一步：默认用本地文件名会部署到一个服务根本不会执行的新文件，
    表现为「部署成功但版本没变」。
    """
    if not service:
        return ""
    code, out, _ = run(client, f"systemctl show {service} -p ExecStart --value")
    if code != 0:
        return ""
    match = re.search(r"path=([^\s;]+)", out)
    return match.group(1) if match else ""


def backup_remote(client, remote_bin, keep):
    """备份现有二进制，只保留最近 keep 份。返回备份路径。"""
    stamp = time.strftime("%Y%m%d-%H%M%S")
    backup = f"{remote_bin}.bak.{stamp}"
    code, _, err = run(client, f"cp -a '{remote_bin}' '{backup}'")
    if code != 0:
        raise RuntimeError(f"备份失败：{err.strip()[:300]}")
    # 清理超量备份（同名规则）
    directory, base = os.path.split(remote_bin)
    pattern = f"{base}.bak.*"
    run(client, f"cd '{directory}' && ls -1t {pattern} 2>/dev/null | tail -n +{keep + 1} | xargs -r rm -f")
    return backup


def restart_and_wait(client, service, wait=20):
    code, out, err = run(client, f"systemctl restart {service}", timeout=120)
    if code != 0:
        raise RuntimeError(f"重启失败：{(err or out).strip()[:300]}")
    deadline = time.time() + wait
    while time.time() < deadline:
        code, out, _ = run(client, f"systemctl is-active {service}")
        if out.strip() == "active":
            return True
        time.sleep(1)
    return False


def health_check(client, urls, retries=3, interval=2):
    """逐个 URL 探活，任何非 2xx/3xx 都算失败。"""
    results = []
    for url in urls:
        ok = False
        for _ in range(retries):
            code, out, _ = run(
                client,
                f"curl -s -o /dev/null -w '%{{http_code}}' --max-time 5 '{url}'",
                timeout=30,
            )
            status = out.strip()
            if code == 0 and re.fullmatch(r"[23]\d\d", status or ""):
                ok = True
                results.append((url, status))
                break
            time.sleep(interval)
        if not ok:
            results.append((url, status or "000"))
            return False, results
    return True, results


# ---------------------------------------------------------------- 主流程

def main():
    parser = argparse.ArgumentParser(description="远程单二进制部署（幂等 + 自动回滚）")
    parser.add_argument("--binary", required=True, help="本地构建产物路径")
    parser.add_argument("--env-file", default="secrets.env", help="凭据文件（默认 ./secrets.env）")
    parser.add_argument("--host", help="SSH 主机（默认取 env 的 SERVER_HOST）")
    parser.add_argument("--ssh-port", type=int, help="SSH 端口（默认取 env 的 SERVER_SSH_PORT 或 22）")
    parser.add_argument("--user", help="SSH 用户（默认取 env 的 SERVER_USER）")
    parser.add_argument("--password", help="SSH 密码（默认取 env 的 SERVER_PASSWORD，不落日志）")
    parser.add_argument("--password-env", default="SERVER_PASSWORD", help="密码在 env 文件里的键名")
    parser.add_argument("--key-file", help="改用私钥认证")
    parser.add_argument("--remote-dir", required=True, help="远端安装目录，如 /opt/durlinks-go")
    parser.add_argument("--remote-name", help="远端文件名（默认取本地文件名）")
    parser.add_argument("--service", default="", help="systemd 服务名；留空则只换文件不重启")
    parser.add_argument("--health", action="append", default=[], help="健康检查 URL，可重复")
    parser.add_argument("--backup-keep", type=int, default=5, help="保留备份份数（默认 5）")
    parser.add_argument("--force", action="store_true", help="即使 sha 相同也重新部署")
    parser.add_argument("--dry-run", action="store_true", help="只检查差异，不上传不重启")
    parser.add_argument("--connect-timeout", type=float, default=20)
    args = parser.parse_args()

    started_all = time.time()
    env = parse_env(args.env_file)
    args.host = args.host or env.get("SERVER_HOST", "")
    args.user = args.user or env.get("SERVER_USER", "root")
    args.ssh_port = args.ssh_port or int(env.get("SERVER_SSH_PORT") or 22)
    args.password = args.password or env.get(args.password_env, "")

    if not args.host:
        sys.exit("缺少 --host，且 env 文件里没有 SERVER_HOST")
    if not args.key_file and not args.password:
        sys.exit(f"缺少密码：--password 或 env 文件的 {args.password_env}")

    binary = os.path.abspath(args.binary)
    if not os.path.isfile(binary):
        sys.exit(f"本地文件不存在：{binary}")

    local_sha = sha256_file(binary)
    local_size = os.path.getsize(binary)

    log(f"目标 {args.user}@{args.host}:{args.ssh_port}", "▶")

    client = connect(args)
    try:
        # 部署目标以服务真正执行的路径为准；只有显式给了 --remote-name 才覆盖
        exec_path = service_binary(client, args.service)
        if args.remote_name:
            remote_bin = f"{args.remote_dir.rstrip('/')}/{args.remote_name}"
        elif exec_path:
            remote_bin = exec_path
        else:
            remote_bin = f"{args.remote_dir.rstrip('/')}/{os.path.basename(binary)}"
        remote_dir = os.path.dirname(remote_bin)

        log(f"部署到 {remote_bin}" + ("（取自 ExecStart）" if exec_path and not args.remote_name else ""))
        log(f"本地 {os.path.basename(binary)} {local_size / 1048576:.1f} MB  sha256={local_sha[:16]}…")

        code, out, _ = run(client, f"test -d '{remote_dir}' && echo ok")
        if out.strip() != "ok":
            sys.exit(f"远端目录不存在：{remote_dir}")

        current_sha = remote_sha(client, remote_bin)
        log(f"远端 sha256={(current_sha or '<无>')[:16]}…")
        if current_sha == local_sha and not args.force:
            log("远端已是最新版本，跳过上传与重启（要强推加 --force）", "✔")
            print(f"\n完成（无需变更）· 总耗时 {time.time() - started_all:.1f}s")
            return

        if args.dry_run:
            log("dry-run：仅比对差异，不做任何改动", "!")
            return

        # 1) 备份
        backup = ""
        if current_sha:
            backup = backup_remote(client, remote_bin, args.backup_keep)
            log(f"已备份 → {os.path.basename(backup)}", "✔")

        # 2) 上传到唯一临时名
        tmp_remote = f"{remote_bin}.new.{int(time.time())}"
        log(f"上传 {local_size / 1048576:.1f} MB …")
        cost = upload(client, binary, tmp_remote)
        log(f"上传完成 {cost:.1f}s（{local_size / 1048576 / max(cost, 0.1):.1f} MB/s）", "✔")

        # 3) 校验临时文件
        uploaded_sha = remote_sha(client, tmp_remote)
        if uploaded_sha != local_sha:
            run(client, f"rm -f '{tmp_remote}'")
            sys.exit(f"上传校验失败：远端 {uploaded_sha[:16]}… ≠ 本地 {local_sha[:16]}…（临时文件已删除）")
        log("sha256 一致", "✔")

        # 4) 原子替换
        code, out, err = run(client, f"chmod 755 '{tmp_remote}' && mv -f '{tmp_remote}' '{remote_bin}'")
        if code != 0:
            run(client, f"rm -f '{tmp_remote}'")
            sys.exit(f"替换失败：{(err or out).strip()[:300]}")
        log("已原子替换（rename）", "✔")

        # 5) 重启
        if args.service:
            if not restart_and_wait(client, args.service):
                sys.exit(f"服务 {args.service} 重启后未进入 active，请立即检查 journalctl -u {args.service}")
            log(f"服务 {args.service} 已 active", "✔")

        # 6) 健康检查 + 自动回滚
        if args.health:
            ok, results = health_check(client, args.health)
            for url, status in results:
                log(f"探活 {url} → {status}", "✔" if ok else "✗")
            if not ok:
                if backup and args.service:
                    log("健康检查未通过，开始回滚 …", "!")
                    run(client, f"mv -f '{backup}' '{remote_bin}' && chmod 755 '{remote_bin}'")
                    restart_and_wait(client, args.service)
                    sys.exit("已回滚到上一版本，请查看服务日志定位原因")
                sys.exit("健康检查未通过（无备份可回滚）")

        log(f"部署完成，耗时 {time.time() - started_all:.1f}s", "★")
    finally:
        client.close()


if __name__ == "__main__":
    main()
