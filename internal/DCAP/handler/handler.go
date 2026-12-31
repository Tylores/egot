package handler

import (
	"net/http"

	"github.com/Tylores/egot/sep"
)

type Handler struct{ data []byte }

func NewHandler() (*Handler, error) {
	dcap := &sep.DeviceCapability{
		PollRateAttr: sep.PollRate,
		FunctionSetAssignmentsBase: &sep.FunctionSetAssignmentsBase{
			Resource: &sep.Resource{HrefAttr: "/dcap"},
			TimeLink: &sep.TimeLink{
				Link: &sep.Link{HrefAttr: "/tm"},
			},
			DemandResponseProgramListLink: &sep.DemandResponseProgramListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/dr"}},
			},
			DERProgramListLink: &sep.DERProgramListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/derp"}},
			},
			ResponseSetListLink: &sep.ResponseSetListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/rsps"}},
			},
			TariffProfileListLink: &sep.TariffProfileListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/tp"}},
			},
			CustomerAccountListLink: &sep.CustomerAccountListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/bill"}},
			},
			PrepaymentListLink: &sep.PrepaymentListLink{
				ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/ppy"}},
			},
		},
		EndDeviceListLink: &sep.EndDeviceListLink{
			ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/edev"}},
		},
		MirrorUsagePointListLink: &sep.MirrorUsagePointListLink{
			ListLink: &sep.ListLink{Link: &sep.Link{HrefAttr: "/mup"}},
		},
	}
	data, err := sep.MarshalXML(dcap)
	if err != nil {
		return nil, err
	}
	return &Handler{data: data}, nil
}

func (h *Handler) GETDeviceCapability(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	if req.Method != http.MethodHead {
		_, _ = w.Write(h.data)
	}
}
