package nats

import (
	"fmt"

	"github.com/nats-io/nats.go/micro"
)

type routeGroup struct {
	baseSubject string
	groupName   string
	svc         micro.Service
	groupMap    map[string]micro.Group
}

type Route struct {
	Name     string
	Path     string
	Ctx      AppContext
	Handler  AppHandler
	Opts     []micro.EndpointOpt
	Metadata map[string]string
	Method   string
}

func NewRouteGroup(baseSubject, group string, svc micro.Service) routeGroup {
	return routeGroup{
		baseSubject: baseSubject,
		groupName:   group,
		svc:         svc,
		groupMap:    make(map[string]micro.Group),
	}
}

func (r *routeGroup) RegisterRoutes(routes ...Route) error {
	for _, v := range routes {
		g, ok := r.groupMap[v.Method]
		baseSubject := fmt.Sprintf("%s.%s.%s", r.baseSubject, r.groupName, v.Method)
		if !ok {
			g = r.svc.AddGroup(baseSubject, micro.WithGroupQueueGroup(r.svc.Info().Name))
			r.groupMap[v.Method] = g
		}

		subject := v.Name

		if v.Path != "" {
			subject = v.Path
		}

		if v.Metadata != nil {
			v.Opts = append(v.Opts, micro.WithEndpointMetadata(v.Metadata))
		}

		v.Opts = append(v.Opts, micro.WithEndpointSubject(subject))

		if err := g.AddEndpoint(v.Name, ErrorHandler(v.Name, v.Ctx, v.Handler), v.Opts...); err != nil {
			return err
		}

	}

	return nil
}
