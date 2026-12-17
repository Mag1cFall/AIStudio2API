package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

const mcpProtocolVersion = "2025-06-18"

// mcpToolAnnotations 是 MCP 工具声明中的行为提示
type mcpToolAnnotations struct {
	ReadOnlyHint bool `json:"readOnlyHint"`
}

// mcpTool 是 MCP 服务器 tools/list 返回的工具定义，InputSchema 保留原始 JSON 属性顺序
type mcpTool struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	InputSchema json.RawMessage     `json:"inputSchema"`
	Annotations *mcpToolAnnotations `json:"annotations,omitempty"`
}

// mcpClient 是基于标准库 HTTP/SSE 的 MCP Streamable HTTP 会话客户端
// sessionID 与 protocol 仅在 initialize 握手阶段写入，后续请求通过 nextID 原子递增分配 JSON-RPC ID
type mcpClient struct {
	endpoint  string
	host      string
	headers   map[string]string
	transport *http.Transport
	http      *http.Client
	sessionID string
	protocol  string
	nextID    atomic.Int64
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *mcpRPCError) Error() string {
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *mcpRPCError    `json:"error"`
}

// connectMCP 经出口代理以服务器的 URL 与头连接 MCP 服务器并完成初始化握手，连接错误以随后调用的方法名说明
func (s *server) connectMCP(ctx context.Context, server aistudio.MCPServer, method string) (*mcpClient, error) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	if s.config.EgressProxy != nil {
		if proxy := s.config.EgressProxy(); proxy != "" {
			proxyURL, err := url.Parse(proxy)
			if err != nil {
				return nil, fmt.Errorf("mcp server %q egress proxy: %w", server.Name, err)
			}
			base.Proxy = http.ProxyURL(proxyURL)
		}
	}
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		base.CloseIdleConnections()
		return nil, fmt.Errorf("mcp server %q url: %w", server.Name, err)
	}
	client := &mcpClient{
		endpoint:  server.URL,
		host:      endpoint.Host,
		headers:   server.Headers,
		transport: base,
		protocol:  mcpProtocolVersion,
	}
	client.http = &http.Client{
		Transport: base,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if req.URL.Host != client.host {
				for name := range client.headers {
					req.Header.Del(name)
				}
				req.Header.Del("Mcp-Session-Id")
			}
			return nil
		},
	}
	if err := client.initialize(ctx); err != nil {
		client.close()
		return nil, fmt.Errorf("mcp server %q %s: %w", server.Name, method, err)
	}
	return client, nil
}

func (c *mcpClient) setHeaders(req *http.Request) {
	if req.URL.Host == c.host {
		for name, value := range c.headers {
			req.Header.Set(name, value)
		}
	}
	if c.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", c.sessionID)
	}
	if c.protocol != "" {
		req.Header.Set("MCP-Protocol-Version", c.protocol)
	}
}

func (c *mcpClient) initialize(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "aistudio2api", "version": ""},
	}
	raw, sessionID, err := c.call(ctx, "initialize", params)
	if err != nil {
		return err
	}
	if sessionID != "" {
		c.sessionID = sessionID
	}
	var initResult struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(raw, &initResult) == nil && initResult.ProtocolVersion != "" {
		c.protocol = initResult.ProtocolVersion
	}
	return c.notify(ctx, "notifications/initialized", nil)
}

func (c *mcpClient) notify(ctx context.Context, method string, params any) error {
	payload := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		payload["params"] = params
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	c.setHeaders(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func (c *mcpClient) call(ctx context.Context, method string, params any) (json.RawMessage, string, error) {
	id := c.nextID.Add(1)
	payload := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	c.setHeaders(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	sessionID := resp.Header.Get("Mcp-Session-Id")
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if msg := strings.TrimSpace(string(snippet)); msg != "" {
			return nil, sessionID, fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
		}
		return nil, sessionID, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	wantID := fmt.Sprintf("%d", id)
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "text/event-stream") {
		msg, err := readMCPSSE(resp.Body, wantID)
		if err != nil {
			return nil, sessionID, err
		}
		if msg.Error != nil {
			return nil, sessionID, msg.Error
		}
		return msg.Result, sessionID, nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, sessionID, err
	}
	var msg mcpRPCResponse
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, sessionID, err
	}
	if msg.Error != nil {
		return nil, sessionID, msg.Error
	}
	return msg.Result, sessionID, nil
}

// readMCPSSE 从 MCP Streamable HTTP 的 SSE 流中读取与 wantID 对应的 JSON-RPC 响应
func readMCPSSE(r io.Reader, wantID string) (mcpRPCResponse, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), 16<<20)
	var dataLines [][]byte
	flush := func() (mcpRPCResponse, bool, error) {
		if len(dataLines) == 0 {
			return mcpRPCResponse{}, false, nil
		}
		payload := bytes.Join(dataLines, []byte("\n"))
		dataLines = dataLines[:0]
		var msg mcpRPCResponse
		if err := json.Unmarshal(payload, &msg); err != nil {
			return mcpRPCResponse{}, false, nil
		}
		if len(msg.ID) > 0 && strings.TrimSpace(string(msg.ID)) == wantID {
			return msg, true, nil
		}
		return mcpRPCResponse{}, false, nil
	}
	for scanner.Scan() {
		line := bytes.TrimSuffix(scanner.Bytes(), []byte("\r"))
		if len(line) == 0 {
			if msg, ok, err := flush(); ok || err != nil {
				return msg, err
			}
			continue
		}
		if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			dataLines = append(dataLines, bytes.Clone(bytes.TrimPrefix(value, []byte(" "))))
		}
	}
	if err := scanner.Err(); err != nil {
		return mcpRPCResponse{}, err
	}
	if msg, ok, err := flush(); ok || err != nil {
		return msg, err
	}
	return mcpRPCResponse{}, errors.New("mcp stream closed without response")
}

func (c *mcpClient) close() {
	if c.sessionID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.endpoint, nil); err == nil {
			c.setHeaders(req)
			if resp, err := c.http.Do(req); err == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
			}
		}
	}
	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

// resolveMCPTools 按 tools/list 把带只读或排除要求的 MCP 服务器换成允许的工具名，没有允许工具的服务器不发送
func (s *server) resolveMCPTools(ctx context.Context, request aistudio.GenerateRequest) (aistudio.GenerateRequest, error) {
	if !slices.ContainsFunc(request.Tools.MCPServers, func(server aistudio.MCPServer) bool {
		return server.ReadOnly || len(server.DisabledTools) > 0
	}) {
		return request, nil
	}
	servers := make([]aistudio.MCPServer, 0, len(request.Tools.MCPServers))
	for _, server := range request.Tools.MCPServers {
		if !server.ReadOnly && len(server.DisabledTools) == 0 {
			servers = append(servers, server)
			continue
		}
		listed, err := s.listMCPTools(ctx, server)
		if err != nil {
			return request, err
		}
		var allowed []string
		for _, tool := range listed {
			readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
			if server.ReadOnly && !readOnly || slices.Contains(server.DisabledTools, tool.Name) ||
				server.AllowedTools != nil && !slices.Contains(server.AllowedTools, tool.Name) {
				continue
			}
			allowed = append(allowed, tool.Name)
		}
		if len(allowed) == 0 {
			continue
		}
		server.AllowedTools, server.ReadOnly, server.DisabledTools = allowed, false, nil
		servers = append(servers, server)
	}
	request.Tools.MCPServers = servers
	request.Tools.ToolConfig.ServerSideInvocations = len(servers) > 0 || slices.Contains(request.Tools.Google, "google_search") || request.Tools.GoogleSearch != nil || len(request.Tools.FileSearch) > 0
	return request, nil
}

// listMCPTools 读取 MCP 服务器 tools/list 返回的全部工具，各工具的 InputSchema 为响应中原样的 JSON
func (s *server) listMCPTools(ctx context.Context, server aistudio.MCPServer) ([]*mcpTool, error) {
	session, err := s.connectMCP(ctx, server, "tools/list")
	if err != nil {
		return nil, err
	}
	defer session.close()
	var tools []*mcpTool
	cursor := ""
	for {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, _, err := session.call(ctx, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("mcp server %q tools/list: %w", server.Name, err)
		}
		var page struct {
			Tools      []*mcpTool `json:"tools"`
			NextCursor string     `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("mcp server %q tools/list: %w", server.Name, err)
		}
		tools = append(tools, page.Tools...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	return tools, nil
}

// callMCPTool 以 JSON 参数调用 MCP 工具，返回文本拼接结果（无文本时回退 structuredContent 的 JSON）与 isError 标志
func (s *server) callMCPTool(ctx context.Context, server aistudio.MCPServer, name string, arguments string) (string, bool, error) {
	var values map[string]any
	if err := json.Unmarshal([]byte(arguments), &values); err != nil {
		return "", false, fmt.Errorf("mcp tool %q arguments: %w", name, err)
	}
	session, err := s.connectMCP(ctx, server, "tools/call "+name)
	if err != nil {
		return "", false, err
	}
	defer session.close()
	raw, _, err := session.call(ctx, "tools/call", map[string]any{"name": name, "arguments": values})
	if err != nil {
		return "", false, fmt.Errorf("mcp server %q tools/call %s: %w", server.Name, name, err)
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent any  `json:"structuredContent"`
		IsError           bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", false, fmt.Errorf("mcp server %q tools/call %s: %w", server.Name, name, err)
	}
	var output strings.Builder
	for _, content := range result.Content {
		if content.Type == "text" {
			output.WriteString(content.Text)
		}
	}
	if output.Len() == 0 && result.StructuredContent != nil {
		encoded, _ := json.Marshal(result.StructuredContent)
		output.Write(encoded)
	}
	return output.String(), result.IsError, nil
}

// mcpApprovalFilter 是 require_approval 对象中 always 或 never 的工具过滤，给出的条件同时满足时匹配
type mcpApprovalFilter struct {
	ToolNames []string `json:"tool_names"`
	ReadOnly  *bool    `json:"read_only"`
}

// matches 返回过滤给出条件且工具满足全部条件
func (filter *mcpApprovalFilter) matches(tool *mcpTool) bool {
	if filter == nil || len(filter.ToolNames) == 0 && filter.ReadOnly == nil {
		return false
	}
	readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	return (len(filter.ToolNames) == 0 || slices.Contains(filter.ToolNames, tool.Name)) && (filter.ReadOnly == nil || *filter.ReadOnly == readOnly)
}

// mcpApproval 表示 MCP 工具的 require_approval 策略
// 省略或 always 表示全部需批准，never 表示均免批；对象过滤时 always 优先于 never，均未命中时仍需批准
type mcpApproval struct {
	never  bool
	always *mcpApprovalFilter
	skip   *mcpApprovalFilter
}

// parseMCPApproval 解析 require_approval 的字符串或过滤对象
func parseMCPApproval(raw json.RawMessage) (mcpApproval, error) {
	if !rawJSONConfigured(raw) {
		return mcpApproval{}, nil
	}
	var value string
	if json.Unmarshal(raw, &value) == nil {
		switch value {
		case "always":
			return mcpApproval{}, nil
		case "never":
			return mcpApproval{never: true}, nil
		}
		return mcpApproval{}, fmt.Errorf("mcp require_approval must be always, never or a filter object")
	}
	var filter struct {
		Always *mcpApprovalFilter `json:"always"`
		Never  *mcpApprovalFilter `json:"never"`
	}
	if err := json.Unmarshal(raw, &filter); err != nil {
		return mcpApproval{}, fmt.Errorf("mcp require_approval: %w", err)
	}
	return mcpApproval{always: filter.Always, skip: filter.Never}, nil
}

func (approval mcpApproval) required(tool *mcpTool) bool {
	return !approval.never && (approval.always.matches(tool) || !approval.skip.matches(tool))
}

// mcpApprovalFunction 是需要批准的 MCP 工具声明给模型的函数名
func mcpApprovalFunction(label string, tool string) string {
	return "mcp__" + label + "__" + tool
}

// mcpApprovalTools 将需批准的 MCP 工具展开为函数声明由服务代执行，同服务器免批工具仍交上游直调
// tool_choice 为 none 或指向普通函数时不展开，限定工具列表时仅展开命中的服务器与工具
func (s *server) mcpApprovalTools(ctx context.Context, tools []responsesTool, choice json.RawMessage, request aistudio.GenerateRequest) (aistudio.GenerateRequest, error) {
	if !slices.ContainsFunc(tools, func(tool responsesTool) bool { return tool.Type == "mcp" }) {
		return request, nil
	}
	config, allowed, err := openAIToolChoice(choice)
	if err != nil || config.Mode == "none" || allowed == nil && len(config.AllowedFunctionNames) > 0 {
		return request, err
	}
	restricted := allowedMCPServers(allowed)
	for _, tool := range tools {
		if tool.Type != "mcp" {
			continue
		}
		approval, err := parseMCPApproval(tool.RequireApproval)
		if err != nil || approval.never {
			continue
		}
		server, err := responsesMCPServer(tool)
		if err != nil {
			return request, err
		}
		if allowed != nil {
			var ok bool
			if server, ok = restrictMCPServer(server, restricted); !ok {
				continue
			}
		} else if server.AllowedTools != nil && len(server.AllowedTools) == 0 {
			continue
		}
		listed, err := s.listMCPTools(ctx, server)
		if err != nil {
			return request, err
		}
		var direct []string
		for _, item := range listed {
			readOnly := item.Annotations != nil && item.Annotations.ReadOnlyHint
			if slices.Contains(server.DisabledTools, item.Name) || server.AllowedTools != nil && !slices.Contains(server.AllowedTools, item.Name) || server.ReadOnly && !readOnly {
				continue
			}
			if !approval.required(item) {
				direct = append(direct, item.Name)
				continue
			}
			name := mcpApprovalFunction(server.Name, item.Name)
			parameters, _ := json.Marshal(item.InputSchema)
			request.Tools.Functions = append(request.Tools.Functions, aistudio.FunctionDeclaration{Name: name, Description: item.Description, Parameters: parameters})
			if len(request.Tools.ToolConfig.AllowedFunctionNames) > 0 {
				request.Tools.ToolConfig.AllowedFunctionNames = append(request.Tools.ToolConfig.AllowedFunctionNames, name)
			}
		}
		if len(direct) > 0 {
			server.AllowedTools, server.ReadOnly, server.DisabledTools = direct, false, nil
			request.Tools.MCPServers = append(request.Tools.MCPServers, server)
			request.Tools.ToolConfig.ServerSideInvocations = true
		}
	}
	return request, nil
}

// mcpApprovalItem 是输入与已保存输出中与 MCP 批准有关的项
type mcpApprovalItem struct {
	Type              string          `json:"type"`
	ID                string          `json:"id"`
	ServerLabel       string          `json:"server_label"`
	Name              string          `json:"name"`
	Arguments         string          `json:"arguments"`
	ApprovalRequestID string          `json:"approval_request_id"`
	Approve           bool            `json:"approve"`
	Reason            string          `json:"reason"`
	Output            *string         `json:"output"`
	Error             json.RawMessage `json:"error"`
}

// mcpApprovalCallID 是批准请求对应的函数调用 ID，批准请求 ID 为 mcpr_ 加调用 ID
func mcpApprovalCallID(id string) string {
	return strings.TrimPrefix(id, "mcpr_")
}

// mcpApprovalTarget 返回需要批准的 MCP 工具函数名对应的服务器标签与工具名
func mcpApprovalTarget(tools []responsesTool, name string) (string, string, bool) {
	for _, tool := range tools {
		if tool.Type != "mcp" {
			continue
		}
		if rest, ok := strings.CutPrefix(name, mcpApprovalFunction(tool.ServerLabel, "")); ok {
			return tool.ServerLabel, rest, true
		}
	}
	return "", "", false
}

// applyMCPApprovals 将输入中的批准请求与批准响应改写为函数调用及函数结果
// execute 为真且尚无对应 mcp_call 时由服务执行已批准调用，返回改写后输入与前置输出的 mcp_call 项
func (s *server) applyMCPApprovals(ctx context.Context, previousID string, tools []responsesTool, input json.RawMessage, execute bool) (json.RawMessage, []map[string]any, error) {
	var heads []responsesItemHead
	if json.Unmarshal(input, &heads) == nil && !slices.ContainsFunc(heads, func(head responsesItemHead) bool { return head.Type == "mcp_approval_response" }) {
		return input, nil, nil
	}
	var raws []json.RawMessage
	if json.Unmarshal(input, &raws) != nil {
		return input, nil, nil
	}
	items := make([]mcpApprovalItem, len(raws))
	for index, raw := range raws {
		_ = json.Unmarshal(raw, &items[index])
	}
	requests := map[string]mcpApprovalItem{}
	executed := map[string]mcpApprovalItem{}
	if previousID != "" {
		raw, _, _ := s.responseStates.Response(previousID, nil)
		var previous struct {
			Output []mcpApprovalItem `json:"output"`
		}
		_ = json.Unmarshal(raw, &previous)
		for _, item := range previous.Output {
			if item.Type == "mcp_approval_request" {
				requests[item.ID] = item
			}
		}
	}
	for _, item := range items {
		switch {
		case item.Type == "mcp_approval_request":
			requests[item.ID] = item
		case item.Type == "mcp_call" && item.ApprovalRequestID != "":
			executed[item.ApprovalRequestID] = item
		}
	}
	rewritten := make([]any, 0, len(raws))
	var calls []map[string]any
	for index, item := range items {
		switch {
		case item.Type == "mcp_approval_request":
			rewritten = append(rewritten, map[string]any{
				"type": "function_call", "call_id": mcpApprovalCallID(item.ID), "name": mcpApprovalFunction(item.ServerLabel, item.Name), "arguments": item.Arguments,
			})
		case item.Type == "mcp_call" && item.ApprovalRequestID != "":
		case item.Type == "mcp_approval_response":
			approval, ok := requests[item.ApprovalRequestID]
			if !ok {
				return nil, nil, fmt.Errorf("mcp_approval_response: approval request %q was not found", item.ApprovalRequestID)
			}
			output := map[string]any{"error": strings.TrimSpace("The user denied this MCP tool call. " + item.Reason)}
			if done, ok := executed[item.ApprovalRequestID]; ok {
				output = map[string]any{"output": done.Output, "error": rawJSONValue(done.Error, nil)}
			} else if item.Approve && !execute {
				output = map[string]any{"output": nil, "error": nil}
			} else if item.Approve {
				call, err := s.approvedMCPCall(ctx, tools, approval)
				if err != nil {
					return nil, nil, err
				}
				calls = append(calls, call)
				output = map[string]any{"output": call["output"], "error": call["error"]}
			}
			encoded, _ := json.Marshal(output)
			rewritten = append(rewritten, map[string]any{"type": "function_call_output", "call_id": mcpApprovalCallID(item.ApprovalRequestID), "output": string(encoded)})
		default:
			rewritten = append(rewritten, raws[index])
		}
	}
	encoded, err := json.Marshal(rewritten)
	return encoded, calls, err
}

// approvedMCPCall 在请求声明的同名 MCP 服务器上执行已批准调用并返回 mcp_call 输出项
// 连接或协议错误记为 mcp_protocol_error（-32603），工具自身报错记为 mcp_tool_execution_error
func (s *server) approvedMCPCall(ctx context.Context, tools []responsesTool, approval mcpApprovalItem) (map[string]any, error) {
	index := slices.IndexFunc(tools, func(tool responsesTool) bool { return tool.Type == "mcp" && tool.ServerLabel == approval.ServerLabel })
	if index < 0 {
		return nil, fmt.Errorf("mcp_approval_response: mcp server %q is not in tools", approval.ServerLabel)
	}
	server, err := responsesMCPServer(tools[index])
	if err != nil {
		return nil, err
	}
	item := map[string]any{
		"id": "mcp_" + mcpApprovalCallID(approval.ID), "type": "mcp_call", "status": "completed", "approval_request_id": approval.ID,
		"server_label": approval.ServerLabel, "name": approval.Name, "arguments": approval.Arguments, "output": nil, "error": nil,
	}
	output, failed, err := s.callMCPTool(ctx, server, approval.Name, approval.Arguments)
	switch {
	case err != nil:
		item["status"], item["error"] = "failed", map[string]any{"type": "mcp_protocol_error", "code": -32603, "message": publicReason(err)}
	case failed:
		item["status"], item["error"] = "failed", map[string]any{"type": "mcp_tool_execution_error", "content": []any{map[string]any{"type": "text", "text": output}}}
	default:
		item["output"] = output
	}
	return item, nil
}
