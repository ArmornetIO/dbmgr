--
-- PostgreSQL database dump
--

\restrict 9LDTACxFHUXRqQRbd8ZNBkcHV40EBMilw11cLHeiVAVPbvNScfRTXZlFdggVU1r

-- Dumped from database version 18.4
-- Dumped by pg_dump version 18.4

SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET transaction_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

--
-- Data for Name: empty_things; Type: TABLE DATA; Schema: public; Owner: -
--



--
-- Data for Name: kinds; Type: TABLE DATA; Schema: public; Owner: -
--

INSERT INTO public.kinds VALUES ('a', 'Alpha') ON CONFLICT DO NOTHING;
INSERT INTO public.kinds VALUES ('b', 'it''s') ON CONFLICT DO NOTHING;


--
-- Data for Name: items; Type: TABLE DATA; Schema: public; Owner: -
--

INSERT INTO public.items VALUES (1, 'a', NULL) ON CONFLICT DO NOTHING;
INSERT INTO public.items VALUES (2, 'b', 'two') ON CONFLICT DO NOTHING;


--
-- Name: items_id_seq; Type: SEQUENCE SET; Schema: public; Owner: -
--

SELECT pg_catalog.setval('public.items_id_seq', 2, true);


--
-- PostgreSQL database dump complete
--

\unrestrict 9LDTACxFHUXRqQRbd8ZNBkcHV40EBMilw11cLHeiVAVPbvNScfRTXZlFdggVU1r

