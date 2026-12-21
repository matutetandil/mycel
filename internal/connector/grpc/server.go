package grpc

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jhump/protoreflect/desc"
	"github.com/jhump/protoreflect/desc/protoparse"
	"github.com/jhump/protoreflect/dynamic"
	"github.com/matutetandil/mycel/v3/internal/connector"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/ratelimit"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// HandlerFunc is a function that handles a gRPC request.
type HandlerFunc func(ctx context.Context, input map[string]interface{}) (interface{}, error)

// ServerConnector exposes gRPC services.
type ServerConnector struct {
	name   string
	config *ServerConfig
	server *grpc.Server
	logger *slog.Logger

	mu             sync.RWMutex
	handlers       map[string]HandlerFunc // "service/method" -> handler
	serviceDescs   map[string]*desc.ServiceDescriptor
	messageFactory *dynamic.MessageFactory
	started        bool

	// rateLimiter is the service-wide limit, set by the runtime when the
	// service writes a rate_limit block. Nil means unlimited.
	rateLimiter *ratelimit.Limiter
}

// NewServerConnector creates a new gRPC server connector.
func NewServerConnector(name string, config *ServerConfig, logger *slog.Logger) *ServerConnector {
	if logger == nil {
		logger = slog.Default()
	}

	return &ServerConnector{
		name:         name,
		config:       config,
		logger:       logger,
		handlers:     make(map[string]HandlerFunc),
		serviceDescs: make(map[string]*desc.ServiceDescriptor),
	}
}

// Name returns the connector name.
func (c *ServerConnector) Name() string {
	return c.name
}

// Type returns the connector type.
func (c *ServerConnector) Type() string {
	return "grpc"
}

// Connect loads proto definitions.
func (c *ServerConnector) Connect(ctx context.Context) error {
	if c.config.ProtoPath != "" || len(c.config.ProtoFiles) > 0 {
		return c.loadProtos()
	}
	return nil
}

// loadProtos parses .proto files and builds service descriptors.
func (c *ServerConnector) loadProtos() error {
	var protoFiles []string

	if len(c.config.ProtoFiles) > 0 {
		protoFiles = c.config.ProtoFiles
	} else if c.config.ProtoPath != "" {
		// Find all .proto files in directory
		err := filepath.Walk(c.config.ProtoPath, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if !info.IsDir() && strings.HasSuffix(info.Name(), ".proto") {
				protoFiles = append(protoFiles, path)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("failed to scan proto directory: %w", err)
		}
	}

	if len(protoFiles) == 0 {
		return nil
	}

	// Parse protos
	parser := protoparse.Parser{
		ImportPaths: []string{c.config.ProtoPath, "."},
	}

	descs, err := parser.ParseFiles(protoFiles...)
	if err != nil {
		return fmt.Errorf("failed to parse proto files: %w", err)
	}

	// Extract service descriptors
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, fd := range descs {
		for _, sd := range fd.GetServices() {
			c.serviceDescs[sd.GetFullyQualifiedName()] = sd
			c.logger.Debug("Loaded gRPC service",
				slog.String("service", sd.GetFullyQualifiedName()),
				slog.Int("methods", len(sd.GetMethods())),
			)
		}
	}

	c.messageFactory = dynamic.NewMessageFactoryWithDefaults()

	// Register file descriptors with the global proto registry so gRPC
	// reflection can serve them to clients like grpcurl.
	for _, fd := range descs {
		c.registerFileDescriptor(fd)
	}

	return nil
}

// registerFileDescriptor registers a jhump FileDescriptor (and its deps) with
// the global protobuf registry so that gRPC server reflection can resolve them.
func (c *ServerConnector) registerFileDescriptor(fd *desc.FileDescriptor) {
	name := fd.GetName()

	// Already registered — skip
	if _, err := protoregistry.GlobalFiles.FindFileByPath(name); err == nil {
		return
	}

	// Register dependencies first (recursive)
	for _, dep := range fd.GetDependencies() {
		c.registerFileDescriptor(dep)
	}

	// Convert jhump descriptor → protobuf FileDescriptorProto → protoreflect FileDescriptor
	fdProto := fd.AsFileDescriptorProto()
	protoFD, err := protodesc.NewFile(fdProto, protoregistry.GlobalFiles)
	if err != nil {
		c.logger.Debug("Failed to convert file descriptor for reflection",
			slog.String("file", name), slog.Any("error", err))
		return
	}

	if err := protoregistry.GlobalFiles.RegisterFile(protoFD); err != nil {
		c.logger.Debug("Failed to register file descriptor for reflection",
			slog.String("file", name), slog.Any("error", err))
	}
}

// Close stops the gRPC server.
func (c *ServerConnector) Close(ctx context.Context) error {
	if c.server != nil {
		c.server.GracefulStop()
	}
	return nil
}

// Health checks if the connector is healthy.
func (c *ServerConnector) Health(ctx context.Context) error {
	if !c.started {
		return fmt.Errorf("server not started")
	}
	return nil
}

// RegisterRoute registers a handler for a gRPC method.
// Operation format: "package.Service/Method" or "Service/Method"
// Multiple flows can register for the same operation (fan-out): the first handler
// returns the gRPC response, additional handlers run concurrently as fire-and-forget.
func (c *ServerConnector) RegisterRoute(operation string, handler func(ctx context.Context, input map[string]interface{}) (interface{}, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.handlers[operation]; ok {
		c.handlers[operation] = HandlerFunc(connector.ChainRequestResponse(
			connector.HandlerFunc(existing),
			connector.HandlerFunc(handler),
			c.logger,
		))
		c.logger.Info("fan-out: multiple flows registered", "operation", operation)
	} else {
		c.handlers[operation] = handler
	}
}

// Start starts the gRPC server.
func (c *ServerConnector) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.started {
		return fmt.Errorf("server already started")
	}

	// Create listener
	addr := fmt.Sprintf("%s:%d", c.config.Host, c.config.Port)
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", addr, err)
	}

	// Build server options
	opts, err := c.buildServerOptions()
	if err != nil {
		lis.Close()
		return err
	}

	// Create server
	c.server = grpc.NewServer(opts...)

	// Register services based on loaded protos and handlers
	if err := c.registerServices(); err != nil {
		return err
	}

	// Enable reflection if configured
	if c.config.Reflection {
		reflection.Register(c.server)
	}

	// Start server in goroutine
	go func() {
		if err := c.server.Serve(lis); err != nil {
			c.logger.Error("gRPC server error", slog.Any("error", err))
		}
	}()

	c.started = true
	c.logger.Info("gRPC server started",
		slog.String("address", addr),
		slog.Bool("reflection", c.config.Reflection),
	)

	return nil
}

// buildServerOptions builds gRPC server options.
//
// A failure to build credentials is returned rather than skipped. It used to be
// discarded with `if err == nil`, which meant a server configured for TLS whose
// certificate could not be loaded started anyway — in plaintext, with the
// operator believing the connection was encrypted. Refusing to start is the
// only safe reading of "I asked for TLS".
func (c *ServerConnector) buildServerOptions() ([]grpc.ServerOption, error) {
	var opts []grpc.ServerOption

	// TLS or mTLS
	if c.config.TLS != nil && c.config.TLS.Enabled {
		// Check if mTLS is configured
		if c.config.Auth != nil && c.config.Auth.Type == "mtls" && c.config.TLS.CAFile != "" {
			tlsCfg, err := BuildMTLSConfig(c.config.TLS)
			if err != nil {
				return nil, fmt.Errorf("mTLS is configured but the credentials could not be built: %w", err)
			}
			if tlsCfg == nil {
				return nil, fmt.Errorf("mTLS is configured but produced no TLS configuration")
			}
			opts = append(opts, grpc.Creds(credentials.NewTLS(tlsCfg)))
		} else {
			if c.config.TLS.CertFile == "" || c.config.TLS.KeyFile == "" {
				return nil, fmt.Errorf("TLS is enabled but no certificate and key were configured")
			}
			creds, err := credentials.NewServerTLSFromFile(c.config.TLS.CertFile, c.config.TLS.KeyFile)
			if err != nil {
				return nil, fmt.Errorf("TLS is enabled but the certificate could not be loaded: %w", err)
			}
			opts = append(opts, grpc.Creds(creds))
		}
	}

	// Rate limiting runs first: a caller over the limit is refused before
	// its credentials are checked.
	if c.rateLimiter != nil {
		unary, stream := rateLimitInterceptors(c.rateLimiter)
		opts = append(opts, grpc.ChainUnaryInterceptor(unary), grpc.ChainStreamInterceptor(stream))
		c.logger.Info("rate limiting enabled", "connector", c.name)
	}

	// Auth interceptors
	if c.config.Auth != nil && c.config.Auth.Type != "" && c.config.Auth.Type != "none" {
		authInterceptor := NewAuthInterceptor(c.config.Auth)
		opts = append(opts, grpc.ChainUnaryInterceptor(authInterceptor.UnaryInterceptor()))
		opts = append(opts, grpc.ChainStreamInterceptor(authInterceptor.StreamInterceptor()))
		c.logger.Info("gRPC authentication enabled", "type", c.config.Auth.Type)
	}

	// Message sizes
	if c.config.MaxRecv > 0 {
		opts = append(opts, grpc.MaxRecvMsgSize(c.config.MaxRecv*1024*1024))
	}
	if c.config.MaxSend > 0 {
		opts = append(opts, grpc.MaxSendMsgSize(c.config.MaxSend*1024*1024))
	}

	return opts, nil
}

// registerServices registers gRPC services based on handlers.
func (c *ServerConnector) registerServices() error {
	// Group handlers by service
	serviceHandlers := make(map[string]map[string]HandlerFunc)

	for op, handler := range c.handlers {
		parts := strings.Split(op, "/")
		if len(parts) != 2 {
			c.logger.Warn("Invalid operation format, expected 'Service/Method'",
				slog.String("operation", op),
			)
			continue
		}

		serviceName := parts[0]
		methodName := parts[1]

		if _, ok := serviceHandlers[serviceName]; !ok {
			serviceHandlers[serviceName] = make(map[string]HandlerFunc)
		}
		serviceHandlers[serviceName][methodName] = handler
	}

	// Register each service
	for serviceName, methods := range serviceHandlers {
		if err := c.registerService(serviceName, methods); err != nil {
			return err
		}
	}

	return nil
}

// registerService registers a single gRPC service.
func (c *ServerConnector) registerService(serviceName string, methods map[string]HandlerFunc) error {
	// Find service descriptor
	var sd *desc.ServiceDescriptor
	for name, desc := range c.serviceDescs {
		if name == serviceName || strings.HasSuffix(name, "."+serviceName) {
			sd = desc
			break
		}
	}

	if sd == nil {
		// Create a dynamic service without proto definition
		return c.registerDynamicService(serviceName, methods)
	}

	// Register service with proto definition
	return c.registerProtoService(sd, methods)
}

// registerProtoService registers a service with proto definition.
func (c *ServerConnector) registerProtoService(sd *desc.ServiceDescriptor, methods map[string]HandlerFunc) error {
	// Build service description
	svcDesc := grpc.ServiceDesc{
		ServiceName: sd.GetFullyQualifiedName(),
		HandlerType: (*interface{})(nil),
		Metadata:    sd.GetFile().GetName(),
	}

	for _, md := range sd.GetMethods() {
		handler, ok := methods[md.GetName()]
		if !ok {
			continue
		}

		methodDesc := md
		h := handler

		if md.IsClientStreaming() || md.IsServerStreaming() {
			// Streaming method
			svcDesc.Streams = append(svcDesc.Streams, grpc.StreamDesc{
				StreamName:    md.GetName(),
				ServerStreams: md.IsServerStreaming(),
				ClientStreams: md.IsClientStreaming(),
				Handler: func(srv interface{}, stream grpc.ServerStream) error {
					return c.handleStream(methodDesc, h, stream)
				},
			})
		} else {
			// Unary method
			svcDesc.Methods = append(svcDesc.Methods, grpc.MethodDesc{
				MethodName: md.GetName(),
				Handler: func(srv interface{}, ctx context.Context, dec func(interface{}) error, interceptor grpc.UnaryServerInterceptor) (interface{}, error) {
					return c.handleUnary(ctx, methodDesc, h, dec, interceptor)
				},
			})
		}
	}

	c.server.RegisterService(&svcDesc, nil)
	return nil
}

// registerDynamicService registers a service without proto definition.
func (c *ServerConnector) registerDynamicService(serviceName string, methods map[string]HandlerFunc) error {
	svcDesc := grpc.ServiceDesc{
		ServiceName: serviceName,
		HandlerType: (*interface{})(nil),
	}

	for methodName, handler := range methods {
		h := handler
		name := methodName

		svcDesc.Methods = append(svcDesc.Methods, grpc.MethodDesc{
			MethodName: name,
			Handler: func(srv interface{}, ctx context.Context, dec func(interface{}) error, interceptor grpc.UnaryServerInterceptor) (interface{}, error) {
				return c.handleDynamicUnary(ctx, "/"+serviceName+"/"+name, h, dec, interceptor)
			},
		})
	}

	c.server.RegisterService(&svcDesc, nil)
	return nil
}

// handleUnary handles a unary RPC call with proto definition.
func (c *ServerConnector) handleUnary(ctx context.Context, md *desc.MethodDescriptor, handler HandlerFunc, dec func(interface{}) error, interceptor grpc.UnaryServerInterceptor) (interface{}, error) {
	// Create input message
	inputMsg := c.messageFactory.NewDynamicMessage(md.GetInputType())

	// Decode request
	if err := dec(inputMsg); err != nil {
		return nil, err
	}

	// The server hands a unary interceptor to the method handler and expects
	// the handler to invoke it — that is what generated code does. This one
	// took the argument and ignored it, so every server-side interceptor was
	// dead: a service configured with auth answered calls carrying no
	// credentials at all, while logging that authentication was enabled.
	return c.throughInterceptor(ctx, inputMsg, interceptor, fullMethodOf(md), func(ctx context.Context) (interface{}, error) {
		return c.serveUnary(ctx, md, handler, inputMsg)
	})
}

// throughInterceptor runs the call through whatever the server chained onto it
// — authentication among them — and calls the flow only if that lets it past.
func (c *ServerConnector) throughInterceptor(ctx context.Context, req interface{}, interceptor grpc.UnaryServerInterceptor, fullMethod string, serve func(context.Context) (interface{}, error)) (interface{}, error) {
	if interceptor == nil {
		return serve(ctx)
	}
	info := &grpc.UnaryServerInfo{FullMethod: fullMethod}
	return interceptor(ctx, req, info, func(ctx context.Context, _ interface{}) (interface{}, error) {
		return serve(ctx)
	})
}

// fullMethodOf builds the /package.Service/Method name a interceptor matches
// its public list against.
func fullMethodOf(md *desc.MethodDescriptor) string {
	return "/" + md.GetService().GetFullyQualifiedName() + "/" + md.GetName()
}

func (c *ServerConnector) serveUnary(ctx context.Context, md *desc.MethodDescriptor, handler HandlerFunc, inputMsg *dynamic.Message) (interface{}, error) {
	// Convert to map
	inputData, err := dynamicMessageToMap(inputMsg)
	if err != nil {
		return nil, err
	}

	c.addHeaders(ctx, inputData)

	// Call handler
	result, err := handler(ctx, inputData)
	// Fire deferred on_drop closure (no-op on success).
	flow.FireDropAspect(ctx, result)
	if err != nil {
		return nil, err
	}

	// Check for grpc_status_code override in response (from response block)
	if resultMap, ok := result.(map[string]interface{}); ok {
		if code, found := connector.ExtractStatusCode(resultMap, "grpc_status_code"); found {
			msg := ""
			if m, exists := resultMap["error"]; exists {
				msg = fmt.Sprintf("%v", m)
				delete(resultMap, "error")
			}
			return nil, status.Error(codes.Code(code), msg)
		}
	}

	// Adapt result to match proto output type:
	// - Single-element array → unwrap to object (GetUser returns [{...}] but proto expects {...})
	// - Array + repeated field → wrap in container (ListUsers returns [{...}] but proto expects {"users": [{...}]})
	result = adaptResultForProto(result, md.GetOutputType())

	// Convert result to output message
	outputMsg := c.messageFactory.NewDynamicMessage(md.GetOutputType())
	if err := mapToDynamicMessage(result, outputMsg); err != nil {
		return nil, err
	}

	return outputMsg, nil
}

// addHeaders puts the call's metadata in the flow's input as input.headers,
// the way an HTTP server puts its request headers there. Written over any
// field of the message named "headers", which the caller controls.
func (c *ServerConnector) addHeaders(ctx context.Context, input map[string]interface{}) {
	if input == nil {
		return
	}
	md, _ := metadata.FromIncomingContext(ctx)
	h := make(http.Header, len(md))
	for name, values := range md {
		for _, v := range values {
			h.Add(name, v)
		}
	}
	input["headers"] = connector.InboundHeaders(h, c.config.ExposeHeaders)
}

// handleDynamicUnary handles a unary RPC call without proto definition.
func (c *ServerConnector) handleDynamicUnary(ctx context.Context, fullMethod string, handler HandlerFunc, dec func(interface{}) error, interceptor grpc.UnaryServerInterceptor) (interface{}, error) {
	// For dynamic calls, we use JSON encoding
	var input map[string]interface{}
	if err := dec(&input); err != nil {
		// Try decoding as bytes
		var data []byte
		if err := dec(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &input); err != nil {
			return nil, err
		}
	}

	if input == nil {
		input = map[string]interface{}{}
	}
	return c.throughInterceptor(ctx, input, interceptor, fullMethod, func(ctx context.Context) (interface{}, error) {
		c.addHeaders(ctx, input)
		return handler(ctx, input)
	})
}

// handleStream handles a streaming RPC call.
func (c *ServerConnector) handleStream(md *desc.MethodDescriptor, handler HandlerFunc, stream grpc.ServerStream) error {
	// For now, we only support simple request-response patterns
	// Full streaming support can be added later

	inputMsg := c.messageFactory.NewDynamicMessage(md.GetInputType())
	if err := stream.RecvMsg(inputMsg); err != nil {
		return err
	}

	inputData, err := dynamicMessageToMap(inputMsg)
	if err != nil {
		return err
	}

	result, err := handler(stream.Context(), inputData)
	// Fire deferred on_drop closure (no-op on success).
	flow.FireDropAspect(stream.Context(), result)
	if err != nil {
		return err
	}

	outputMsg := c.messageFactory.NewDynamicMessage(md.GetOutputType())
	if err := mapToDynamicMessage(result, outputMsg); err != nil {
		return err
	}

	return stream.SendMsg(outputMsg)
}

// dynamicMessageToMap converts a dynamic protobuf message to a map.
func dynamicMessageToMap(msg *dynamic.Message) (map[string]interface{}, error) {
	data, err := msg.MarshalJSON()
	if err != nil {
		return nil, err
	}

	var result map[string]interface{}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}

	return result, nil
}

// mapToDynamicMessage converts a map/interface to a dynamic protobuf message.
func mapToDynamicMessage(data interface{}, msg *dynamic.Message) error {
	jsonData, err := json.Marshal(data)
	if err != nil {
		return err
	}

	return msg.UnmarshalJSON(jsonData)
}

// adaptResultForProto adapts a flow result to match the expected proto output type.
// - Single-element array → unwrap to object (e.g., GetUser returns [{...}] → {...})
// - Multi-element array + repeated field → wrap in container (e.g., [{...}] → {"users": [{...}]})
func adaptResultForProto(result interface{}, msgDesc *desc.MessageDescriptor) interface{} {
	if msgDesc == nil {
		return result
	}

	// Check if the output type has a repeated field (list container)
	hasRepeated := false
	for _, fd := range msgDesc.GetFields() {
		if fd.IsRepeated() {
			hasRepeated = true
			break
		}
	}

	switch v := result.(type) {
	case []map[string]interface{}:
		if hasRepeated {
			// Wrap array in the first repeated field
			for _, fd := range msgDesc.GetFields() {
				if fd.IsRepeated() {
					return map[string]interface{}{fd.GetName(): v}
				}
			}
		}
		// Unwrap single-element array for non-list types
		if len(v) == 1 {
			return v[0]
		}
	case []interface{}:
		if hasRepeated {
			for _, fd := range msgDesc.GetFields() {
				if fd.IsRepeated() {
					return map[string]interface{}{fd.GetName(): v}
				}
			}
		}
		if len(v) == 1 {
			return v[0]
		}
	}

	return result
}

// FindSymbol looks up a service by name.
func (c *ServerConnector) FindSymbol(name string) (*desc.ServiceDescriptor, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if sd, ok := c.serviceDescs[name]; ok {
		return sd, nil
	}

	// Try to find by short name
	for fullName, sd := range c.serviceDescs {
		if strings.HasSuffix(fullName, "."+name) {
			return sd, nil
		}
	}

	return nil, fmt.Errorf("symbol not found: %s", name)
}

// ListServices returns all registered service names.
func (c *ServerConnector) ListServices() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var services []string
	for name := range c.serviceDescs {
		services = append(services, name)
	}
	return services
}

// InboundOnly implements connector.InboundOnly: this connector listens.
func (c *ServerConnector) InboundOnly() bool { return true }
