"""用本地假 Claude 与构造产物验证评测、汇总和 UTF-8 工作流。"""
import contextlib
from concurrent.futures import ThreadPoolExecutor
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import zipfile

SKILL = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(SKILL))
from scripts import aggregate_benchmark, improve_description, quick_validate, run_eval, utils

spec = importlib.util.spec_from_file_location("skill_review_viewer", SKILL / "eval-viewer/generate_review.py")
viewer = importlib.util.module_from_spec(spec)
spec.loader.exec_module(viewer)


class TriggerTests(unittest.TestCase):
    """验证真实子进程管道及执行失败与合法负例的区别。"""

    def invoke_fake(self, code, timeout=2):
        """用本地 Python 子进程替换 Claude，保持实际管道行为。"""
        native_popen = subprocess.Popen

        def start(_command, **options):
            """保留被测工作目录和管道配置，仅替换实际执行程序。"""
            return native_popen([sys.executable, "-u", "-c", code], **options)

        with tempfile.TemporaryDirectory(prefix="触发 评测 ") as folder, \
             patch.object(run_eval.subprocess, "Popen", side_effect=start), \
             patch.object(run_eval.uuid, "uuid4", return_value=SimpleNamespace(hex="12345678abcdef")), \
             contextlib.redirect_stderr(io.StringIO()):
            try:
                return run_eval.run_single_query("中文查询", "sample", "中文技能说明", timeout, folder)
            finally:
                self.assertFalse(list((Path(folder) / ".claude/commands").glob("*.md")))

    def test_final_line_without_newline_is_detected(self):
        """进程退出前最后一条未换行的助手消息仍可判定触发。"""
        event = {"type": "assistant", "message": {"content": [{"type": "tool_use", "name": "Skill", "input": {"skill": "sample-skill-12345678"}}]}}
        code = f"import sys,time; sys.stdout.write({json.dumps(event)!r}); sys.stdout.flush(); time.sleep(0.05)"
        self.assertTrue(self.invoke_fake(code))

    def test_partial_tool_input_is_detected(self):
        """流式工具输入在完整助手消息出现前也能完成触发判定。"""
        events = [{"type": "stream_event", "event": {"type": "content_block_start", "content_block": {"type": "tool_use", "name": "Skill"}}},
                  {"type": "stream_event", "event": {"type": "content_block_delta", "delta": {"type": "input_json_delta", "partial_json": '{"skill":"sample-skill-12345678"}'}}}]
        payload = "\n".join(json.dumps(event) for event in events) + "\n"
        self.assertTrue(self.invoke_fake(f"import sys,time; sys.stdout.write({payload!r}); sys.stdout.flush(); time.sleep(0.1)"))

    def test_valid_nontrigger_is_false(self):
        """合法完成但未调用技能时返回未触发。"""
        self.assertFalse(self.invoke_fake('print(\'{"type":"result","is_error":false}\')'))

    def test_cli_failure_is_not_a_negative_decision(self):
        """命令失败须保留退出码与错误详情而非返回 False。"""
        with self.assertRaisesRegex(RuntimeError, "退出码=7.*fake failure"):
            self.invoke_fake('import sys; sys.stderr.write("fake failure"); sys.exit(7)')

    def test_terminal_result_must_still_have_a_successful_exit(self):
        """正常 result 后进程失败时，不得把负例记成通过。"""
        with self.assertRaisesRegex(RuntimeError, "退出码=7"):
            self.invoke_fake('import sys; print(\'{"type":"result","is_error":false}\', flush=True); sys.exit(7)')

    def test_timeout_is_not_a_negative_decision(self):
        """请求超时必须中断评分。"""
        with self.assertRaises(TimeoutError):
            self.invoke_fake('import time; time.sleep(5)', timeout=0.05)

    def test_reported_error_is_not_a_negative_decision(self):
        """CLI 已明确报告错误时不会被当作正常负例。"""
        with self.assertRaisesRegex(RuntimeError, "模型错误"):
            self.invoke_fake('print(\'{"type":"result","is_error":true,"result":"模型错误"}\')')

    def test_worker_failure_aborts_scoring(self):
        """工作进程异常不能让不应触发的负例假通过。"""
        with patch.object(run_eval, "ProcessPoolExecutor", ThreadPoolExecutor), \
             patch.object(run_eval, "run_single_query", side_effect=OSError("fake worker failure")), \
             contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaisesRegex(OSError, "fake worker failure"):
                run_eval.run_eval([{"query": "negative", "should_trigger": False}], "sample", "description", 1, 1, Path.cwd())

    def test_real_negative_decision_still_passes(self):
        """修复执行错误计分后，合法负例仍正常通过。"""
        with patch.object(run_eval, "ProcessPoolExecutor", ThreadPoolExecutor), \
             patch.object(run_eval, "run_single_query", return_value=False):
            result = run_eval.run_eval([{"query": "negative", "should_trigger": False}], "sample", "description", 1, 1, Path.cwd())
        self.assertEqual(result["summary"], {"total": 1, "passed": 1, "failed": 0})


class ArtifactTests(unittest.TestCase):
    """验证文档约定目录可被汇总、展示和中文校验打包消费。"""

    def test_flat_and_repeated_runs_share_metadata_and_scores(self):
        """说明中的单次目录和旧重复运行目录均可汇总并显示元数据。"""
        for repeated in (False, True):
            with self.subTest(repeated=repeated), tempfile.TemporaryDirectory(prefix="评测 汇总 ") as folder:
                root = Path(folder)
                case = root / ("eval-2" if repeated else "中文用例")
                case.mkdir()
                (case / "eval_metadata.json").write_text(json.dumps({"eval_id": 2, "prompt": "中文任务"}, ensure_ascii=False), encoding="utf-8")
                run = case / "with_skill"
                if repeated:
                    run /= "run-1"
                (run / "outputs").mkdir(parents=True)
                (run / "outputs/result.txt").write_text("中文产物", encoding="utf-8")
                (run / "grading.json").write_text(json.dumps({"summary": {"pass_rate": 1, "passed": 1, "failed": 0, "total": 1}, "expectations": [{"text": "内容正确", "passed": True, "evidence": "中文证据"}]}, ensure_ascii=False), encoding="utf-8")
                (run / "timing.json").write_text(json.dumps({"total_duration_seconds": 3, "total_tokens": 12}), encoding="utf-8")
                with contextlib.redirect_stderr(io.StringIO()):
                    results = aggregate_benchmark.load_run_results(root)
                self.assertEqual(len(results["with_skill"]), 1)
                self.assertEqual(results["with_skill"][0]["pass_rate"], 1)
                self.assertEqual(results["with_skill"][0]["eval_id"], 2)
                self.assertEqual(results["with_skill"][0]["time_seconds"], 3)
                runs = viewer.find_runs(root)
                self.assertEqual(len(runs), 1)
                self.assertEqual(runs[0]["prompt"], "中文任务")
                self.assertEqual(runs[0]["eval_id"], 2)
                self.assertEqual(runs[0]["outputs"][0]["content"], "中文产物")
                for command in ([sys.executable, "-B", "-m", "scripts.aggregate_benchmark", str(root), "--skill-name", "sample"],
                                [sys.executable, "-B", "eval-viewer/generate_review.py", str(root), "--static", str(root / "review.html"), "--benchmark", str(root / "benchmark.json")]):
                    result = subprocess.run(command, cwd=SKILL, capture_output=True, encoding="utf-8")
                    self.assertEqual(result.returncode, 0, result.stderr)
                benchmark = json.loads((root / "benchmark.json").read_text(encoding="utf-8"))
                self.assertTrue(benchmark["runs"])
                html = (root / "review.html").read_text(encoding="utf-8")
                embedded, _ = json.JSONDecoder().raw_decode(html.split("const EMBEDDED_DATA = ", 1)[1])
                self.assertEqual(embedded["runs"][0]["outputs"][0]["content"], "中文产物")
                self.assertEqual(embedded["runs"][0]["prompt"], "中文任务")

    def test_utf8_skill_can_be_validated_parsed_and_packaged(self):
        """系统默认编码为 cp936 时，UTF-8 技能仍可校验、读取和打包。"""
        content = '---\nname: sample\ndescription: 中文技能说明\n---\n\n中文正文 😀\n'
        native_read = Path.read_text

        def read_with_cp936_default(path, *args, **kwargs):
            """仅在调用方未指定编码时模拟 Windows 的系统默认编码。"""
            if not args:
                kwargs.setdefault("encoding", "cp936")
            return native_read(path, *args, **kwargs)

        with tempfile.TemporaryDirectory(prefix="中文 技能 ") as folder:
            root = Path(folder)
            skill = root / "sample"
            skill.mkdir()
            (skill / "SKILL.md").write_text(content, encoding="utf-8")
            with patch.object(Path, "read_text", read_with_cp936_default):
                self.assertTrue(quick_validate.validate_skill(skill)[0])
                self.assertEqual(utils.parse_skill_md(skill), ("sample", "中文技能说明", content))
            environment = dict(os.environ, PYTHONUTF8="0", PYTHONIOENCODING="cp936")
            result = subprocess.run([sys.executable, "-B", "-m", "scripts.package_skill", str(skill), str(root)], cwd=SKILL, env=environment, capture_output=True, encoding="utf-8")
            self.assertEqual(result.returncode, 0, result.stderr)
            with zipfile.ZipFile(root / "sample.skill") as archive:
                packaged = archive.read("sample/SKILL.md")
                self.assertEqual(packaged, (skill / "SKILL.md").read_bytes())
                self.assertIn("中文正文 😀", packaged.decode("utf-8"))

    def test_description_subprocess_uses_utf8_both_directions(self):
        """默认 cp936 时，子进程收到准确 UTF-8 输入并返回完整中文回复。"""
        native_run = subprocess.run
        prompt = "中文提示 😀"
        response = "中文回复 😀"
        code = f"import sys; data=sys.stdin.buffer.read(); assert data == {prompt.encode('utf-8')!r}, data.hex(); sys.stdout.buffer.write({response.encode('utf-8')!r})"

        def run_fake(_command, **options):
            """仅在调用方未指定时模拟系统管道默认编码。"""
            options.setdefault("encoding", "cp936")
            return native_run([sys.executable, "-c", code], **options)

        with patch.object(improve_description.subprocess, "run", side_effect=run_fake), contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(improve_description._call_claude(prompt, None, timeout=2), response)


if __name__ == "__main__":
    unittest.main()
