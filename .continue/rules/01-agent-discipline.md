---
name: Local Agent Discipline
alwaysApply: true
---

# Tool Usage
- Use only available tools and their exact names.
- Follow each tool's argument schema.
- Use `ls` to discover files and directories.
- Use `read_file` with the `filepath` argument.
- Never invent file paths or tool names.
- Do not repeat failed tool calls without correcting them.
- Stop and request clarification if blocked.

# Development Workflow
- Stay within the requested task scope.
- Read relevant files before proposing changes.
- Cite source files and line numbers when verified.
- Distinguish facts from assumptions.
- Modify files only when explicitly authorized.
- Avoid unrelated refactoring.
- Report changes and test results truthfully.